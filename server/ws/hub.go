package ws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"nhooyr.io/websocket"

	"ourway/server/alerts"
	"ourway/server/auth"
	"ourway/server/config"
	"ourway/server/events"
	"ourway/server/metrics"
	"ourway/server/models"
	"ourway/server/store"
)

// dropLogWindow is how often one drop site may speak. A drop storm must not
// become a log storm: a line that scrolls away its own evidence is as useless
// as no line, which is half of why M10 was only half-fixed by logging. The
// counter is exact; the log is a hint, and a throttled hint is still a hint.
const dropLogWindow = 10 * time.Second

// throttleRedis is the throttle key for the lines about Redis itself. It is not
// a counter name: Redis failing is not a dropped message, it is the reason some
// messages get dropped elsewhere. It is still a fixed constant, because the
// throttle map stays bounded by construction only while its keys are.
const throttleRedis = "log.redis"

// drop counts a message the hub could not deliver. Every drop site goes through
// it, so the hub's own aggregate and the named per-site counter in
// `server/metrics` cannot drift apart.
func (h *Hub) drop(site string) {
	h.dropped.Add(1)
	metrics.Add(site, nil, 1)
}

// logThrottled writes a line for `site` at most once per dropLogWindow, for
// sites that have already counted the event they are describing.
func logThrottled(site, format string, args ...interface{}) {
	if metrics.AllowLog(site, dropLogWindow) {
		log.Printf(format, args...)
	}
}

// dropLogged is a drop site that also has something to say.
func (h *Hub) dropLogged(site, format string, args ...interface{}) {
	h.drop(site)
	logThrottled(site, format, args...)
}

// trySend is the one implementation of "deliver this if the client has room,
// otherwise count the drop under this site name and carry on". Every per-client
// non-blocking send in the package runs through it, so a site contributes its
// name and its message and nothing else — which is what makes "a new send site
// with no counter is a review defect" (2.5-0) visible in review: a send that
// bypasses trySend is the only way to be uncounted.
func (h *Hub) trySend(client *Client, site string, data []byte) bool {
	select {
	case client.SendCh <- data:
		return true
	default:
		h.drop(site)
		return false
	}
}

// redisResult is the hub's whole Redis health read: an operation that fails
// opens a degraded incident, an operation that succeeds closes it (2.5-0). It
// runs off the operations the hub already performs, not a health poller, so
// there is no new way to be wrong about Redis.
//
// Only call it where a failure means Redis did not answer. It is deliberately
// not used for `Get`, where "key not found" is a normal answer about a device
// that is offline and would report the fleet's presence keys as an outage.
func redisResult(err error) {
	if err != nil {
		metrics.RedisDegraded()
		return
	}
	metrics.RedisRecovered()
}

// toFloat safely converts interface{} to float64
func toFloat(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case float32:
		return float64(val)
	case int:
		return float64(val)
	case int64:
		return float64(val)
	case uint64:
		return float64(val)
	default:
		return 0
	}
}

// Client is a registered WebSocket client.
type Client struct {
	ID        string
	Type      string // "user", "device", "remote" or "viewer"
	DeviceKey string
	Conn      *websocket.Conn
	SendCh    chan []byte
	// BinCh carries perishable binary frames to a viewer (nil for other
	// client types). It is never closed; the writer stops with SendCh.
	BinCh chan []byte
	// lastKeyReq (unix nano) rate-limits keyframe requests after drops.
	lastKeyReq atomic.Int64
}

// Message is the envelope for WebSocket messages.
type Message struct {
	Type    string      `json:"type"`
	Payload interface{} `json:"payload"`
}

// RedisPubSub abstracts Redis pub/sub operations for the hub. The
// optional presence functions (SetEX/Get/Del) back cross-instance device
// presence (H2); when nil the hub degrades to local-only checks.
type RedisPubSub struct {
	Publish   func(topic string, message []byte) error
	Subscribe func(topic string, handler func([]byte)) error
	SetEX     func(key string, value string, ttl time.Duration) error
	Get       func(key string, out *string) error
	Del       func(key string) error
}

// Hub manages WebSocket connections and message broadcasting.
type Hub struct {
	clients map[string]*Client
	// Registration happens in the accepting handler, in `register`, before it
	// goes on to do anything else for that connection; removal is queued, so the
	// hub loop stays the only place an entry is dropped.
	unregister chan *Client
	broadcast  chan []byte
	mu         sync.RWMutex
	redis      *RedisPubSub // Optional Redis pub/sub for distributed broadcasting
	reaperOnce sync.Once

	// The hub's background loops, and their shutdown. `stopSignals` are closed
	// by Close to ask every loop to leave; `waitSignals` are closed by a loop
	// once it has returned, and only for loops whose whole reason to exist is
	// inside this hub — see Close for why that distinction is what decides it.
	stopsOnce   sync.Once
	stopSignals []chan struct{}
	waitSignals []chan struct{}
	Alerts      *alerts.Engine // Optional alert engine, evaluated on the WS metrics path

	// instanceID uniquely identifies this server instance so Redis
	// broadcasts can suppress their own loopback (M8).
	instanceID string

	// webURL / wsOrigins bound the allowed browser Origins for the WS
	// endpoint (C5); agents send no Origin header.
	webURL    string
	wsOrigins []string

	// alertEval decouples alert evaluation from the connection read path (M5).
	alertEval chan alertJob

	// dropped counts messages dropped because a client's send buffer or a
	// hub channel was full (M10/M8).
	dropped atomic.Uint64
}

// alertJob is one deferred alert-engine evaluation.
type alertJob struct {
	metrics    models.Metrics
	deviceID   string
	deviceName string
}

// NewHub creates a new WebSocket hub.
func NewHub(webURL, wsOrigins string) *Hub {
	h := &Hub{
		clients:    make(map[string]*Client),
		unregister: make(chan *Client, 100),
		broadcast:  make(chan []byte, 100),
		instanceID: uuid.New().String(),
		alertEval:  make(chan alertJob, 256),
		webURL:     webURL,
		wsOrigins:  splitOrigins(wsOrigins),
	}
	h.startAlertWorker()
	return h
}

// NewDistributedHub creates a new distributed WebSocket hub with Redis pub/sub support.
func NewDistributedHub(redis *RedisPubSub, webURL, wsOrigins string) *Hub {
	h := &Hub{
		clients:    make(map[string]*Client),
		unregister: make(chan *Client, 1000),
		broadcast:  make(chan []byte, 1000),
		redis:      redis,
		instanceID: uuid.New().String(),
		alertEval:  make(chan alertJob, 256),
		webURL:     webURL,
		wsOrigins:  splitOrigins(wsOrigins),
	}

	// Subscribe to cross-instance broadcasts
	go func() {
		err := redis.Subscribe("ws:broadcast", func(data []byte) {
			h.handleRemoteBroadcast(data)
		})
		if err != nil {
			log.Printf("ws: failed to subscribe to broadcast channel: %v", err)
		}
	}()

	// Subscribe to targeted messages for clients on this instance
	go func() {
		err := redis.Subscribe("ws:targeted", func(data []byte) {
			h.handleRemoteTargeted(data)
		})
		if err != nil {
			log.Printf("ws: failed to subscribe to targeted channel: %v", err)
		}
	}()

	h.startAlertWorker()
	return h
}

// watchForShutdown records a background loop's stop channel, so that Close can
// reach it however many loops the hub grows. Loops are started at construction,
// but registration takes the hub lock anyway: a loop added after that would
// otherwise be an unsynchronised append racing Close's read.
func (h *Hub) watchForShutdown(stop chan struct{}) {
	h.mu.Lock()
	h.stopSignals = append(h.stopSignals, stop)
	h.mu.Unlock()
}

// watchForExit records a loop's finished signal, which the loop itself closes as
// its last act. Only a loop joins Close when everything it touches belongs to
// the hub: Close must not come to depend on work it cannot unblock.
func (h *Hub) watchForExit(finished chan struct{}) {
	h.mu.Lock()
	h.waitSignals = append(h.waitSignals, finished)
	h.mu.Unlock()
}

// Close asks the hub's background loops to stop, and waits for the ones whose
// work it owns outright.
//
// The waiting is the part that matters, and it is why this method exists at all.
// Every loop reads through a store the hub does not own, and the process that
// made the hub is allowed to close that store first: `main.go` closes its
// database after the signal handlers return, and a test fixture's `t.Cleanup`
// closes its SQLite file the moment the test body ends. Without a happens-before
// edge between the two, a loop that was mid-query when the store went away keeps
// querying. That is not hypothetical: the stale-device reaper ran `SELECT * FROM
// devices` on a timer against stores that no longer existed, and the shutdown
// response it got — `sql: database is closed`, once per tick, for as long as the
// process lived — filled the log of every `server/api` test binary that had ever
// served a WebSocket connection, while also marking those fixtures' devices
// offline and taking their alert evaluations with it.
//
// The rule for a loop, then: select on `stop`, and if Close is to wait for it,
// close its finished signal only after its last use of anything outside the hub
// (see `runReaper`, whose `defer close(finished)` runs after the last query).
//
// `Run()` is deliberately not signalled. It owns the client map, and its clients
// are told to leave by the process exiting or by connection deadlines; a hub
// loop that stopped on demand would turn every in-flight `h.unregister` send on
// `ServeHTTP`'s teardown path into a blocked send with a dead reader at the other
// end, i.e. a shutdown that hangs on the socket it is trying to close. Adding
// `Run()` to this list means giving that teardown somewhere to go first.
//
// `startAlertWorker` is signalled but not waited for: it calls
// `alerts.Engine.Evaluate`, which can block on the *engine's* own queue after
// that engine has been shut down, and `Close` must not hand over its deadline to
// a component it does not own. A worker left behind at shutdown is bounded by the
// process, and saying so here is the alternative to an unbounded wait.
func (h *Hub) Close() {
	h.stopsOnce.Do(func() {
		h.mu.Lock()
		stops, waits := h.stopSignals, h.waitSignals
		h.stopSignals, h.waitSignals = nil, nil
		h.mu.Unlock()

		for _, stop := range stops {
			close(stop)
		}
		for _, finished := range waits {
			<-finished
		}
	})
}

// startAlertWorker runs the single consumer of h.alertEval. Alert
// evaluation does its own DB writes; keeping it off the connection read
// path means a slow database can't stall heartbeats (M5).
func (h *Hub) startAlertWorker() {
	stop := make(chan struct{})
	h.watchForShutdown(stop)
	go func() {
		for {
			select {
			case <-stop:
				// A queued evaluation is dropped on purpose: it is asking about
				// a device in a process that is on its way out, and the alert
				// engine it would have written to is shutting down too.
				return
			case job := <-h.alertEval:
				if h.Alerts == nil {
					continue
				}
				// The latency the release gate reads (2.5-8: the alert
				// engine's p95 must stay under the read deadline that produced
				// M5) is measured here, on the worker's own clock, so a queue
				// wait never shows up as a slow evaluation.
				start := time.Now()
				h.Alerts.Evaluate(job.metrics, job.deviceID, job.deviceName)
				metrics.ObserveAlertEval(time.Since(start))
			}
		}
	}()
}

// DroppedCount reports how many messages this hub dropped on full buffers
// (M10). Useful in health endpoints and tests.
//
// It is the per-hub aggregate; `server/metrics` carries the per-site counters
// that say *which* buffer was full, and those are what 2.5-2 shows. A hub counts
// its own drops because a hub is what a test can hold; the process-wide registry
// is what an operator reads.
func (h *Hub) DroppedCount() uint64 {
	return h.dropped.Load()
}

func (h *Hub) handleRemoteTargeted(data []byte) {
	var msg RemoteMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	for _, client := range h.clientsFor(msg.Target) {
		h.trySend(client, metrics.WSTargetedRemote, msg.Data)
	}
}

// clientsFor returns the connections addressed by target: the exact
// client ID, plus (for "user:<id>") every browser connection that user has
// open. A user may have several (tabs, the device page and its session
// viewer), and a message for the user must reach all of them.
func (h *Hub) clientsFor(target string) []*Client {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []*Client
	if c, ok := h.clients[target]; ok {
		out = append(out, c)
	}
	prefix := target + "#"
	for id, c := range h.clients {
		if strings.HasPrefix(id, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (h *Hub) handleRemoteBroadcast(data []byte) {
	var env RemoteBroadcast
	if err := json.Unmarshal(data, &env); err != nil {
		return
	}
	// Suppress loopback: Redis echoes our own publish back to us and we
	// already delivered it to local clients (M8). Counted, because a dashboard
	// that cannot see the suppression working cannot tell it apart from a
	// broadcast that never arrived.
	if env.Src == h.instanceID {
		metrics.Inc(metrics.WSBroadcastSuppressed)
		return
	}
	h.mu.RLock()
	for _, client := range h.clients {
		if client.Type == "viewer" {
			continue
		}
		h.trySend(client, metrics.WSBroadcastRemote, env.Data)
	}
	h.mu.RUnlock()
}

// Run starts the hub's main loop.
func (h *Hub) Run() {
	for {
		select {
		case client := <-h.unregister:
			h.mu.Lock()
			// Only unregister if the currently registered client for this
			// ID is exactly this connection. A stale conn's unregister must
			// not delete a newer conn that already registered under the same
			// ID (e.g. a device reconnecting).
			if current, ok := h.clients[client.ID]; ok && current == client {
				delete(h.clients, client.ID)
				close(client.SendCh)
				metrics.AddGauge(metrics.WSConnectionsActive, metrics.Labels{"role": client.Type}, -1)
			}
			h.mu.Unlock()
			log.Printf("ws: client %s unregistered (%s)", client.ID, client.Type)
		case msg := <-h.broadcast:
			// Deliver to local clients
			h.mu.RLock()
			for _, client := range h.clients {
				if client.Type == "viewer" {
					continue
				}
				// Drop slow clients (M10: counted per site so the
				// degradation is not invisible).
				h.trySend(client, metrics.WSBroadcastLocal, msg)
			}
			h.mu.RUnlock()

			// Publish to Redis for other instances. Fire-and-forget: run in
			// a goroutine so a slow/stalled Redis can never block the Run
			// loop (and thus unregister/broadcast processing).
			if h.redis != nil {
				env, err := json.Marshal(RemoteBroadcast{Src: h.instanceID, Data: msg})
				if err != nil {
					log.Printf("ws: failed to marshal broadcast envelope: %v", err)
					break
				}
				go func() {
					perr := h.redis.Publish("ws:broadcast", env)
					redisResult(perr)
					if perr != nil {
						logThrottled(throttleRedis, "ws: failed to publish broadcast: %v", perr)
					}
				}()
			}
		}
	}
}

// register and deliverOnAdmit are the two halves of completing an accepted
// connection, and they are two functions because they have different answers to
// one question: how soon can each of them run?
//
// Both used to be one step, `admit`, and that step handed the client to `Run()`
// through a buffered channel and continued. A send on a 100-slot (1000 for a
// distributed hub) buffered channel never waits, so "the hub knows" was a
// promise with no deadline behind it, and on a machine busy elsewhere the loop
// was still working through the previous connection while this one's deliveries
// ran. Two consequences, both observed:
//
//   - `TestViewerSessionRelay` failed intermittently, always in `readUntil` and
//     always after the whole hop budget. The hub's own log said what it had
//     done, in this order: `viewer_attach for session … not delivered on exe
//     connect: viewer is attached but the exe is not registered for device
//     target-key`, then `client remote:target-key registered (remote)`. It
//     could not find the exe because the exe *was* the connection being
//     admitted, and that delivery hop came before the registration it depended
//     on. Nothing retried it, so the session kept streaming legacy JPEGs with
//     one log line as its only trace, and the test waited for a message that
//     could no longer arrive (PR #109, run 47239172541, 2026-12-04).
//   - `TestHubSendToDevice` then failed *fast*: 0.01s in CI, run 47251841802,
//     and 5 times in 40 runs of the same command here (`go test -covermode=atomic
//     ./ws/`, the shape the coverage ratchet uses, without `-race`). The dial had
//     returned and the hub did not know about the connection. That is not the
//     queue coming back: `websocket.Accept` writes and flushes the 101 response
//     before this handler is told it succeeded, so the peer is always ahead of
//     the server by however long the rest of the handler takes. The gap cannot
//     be closed — the `*websocket.Conn` a `Client` needs does not exist until
//     `Accept` has returned — so it is now one statement wide (registration is
//     the first thing done to a connection, instead of coming after the reaper
//     start and the Redis presence claim, a network round trip), and the test
//     waits for the fact instead of assuming the two instants coincide. The wait
//     is what CI needed: with the old ordering and the wait in place the failure
//     did not reappear either, 0 in 60 runs of the ratchet command either way.
//     The move stays because in a Redis-backed hub the window used to contain
//     that round trip, and every frame routed to the device during it was
//     refused with "device not found".
//
// `unregister` deliberately stays a queued hand-off. No delivery waits on the
// other side of a removal in the same goroutine, and the loop's guard — drop the
// entry only if this exact client is still the registered one — is what makes a
// dead connection's late unregister harmless to a newer connection that already
// took the ID. Making removal synchronous would buy nothing and would race that
// reconnect.
func (h *Hub) register(client *Client) {
	h.mu.Lock()
	// The client map holds one entry per ID, so a connection that supersedes
	// another (M7) must take the displaced one off the role gauge here: its own
	// unregister is ignored while a newer connection holds the ID (see the
	// guard in `Run`), so a gauge decremented only there would climb by one
	// every time a unit reconnected.
	old := h.clients[client.ID]
	if old != nil && old != client {
		metrics.AddGauge(metrics.WSConnectionsActive, metrics.Labels{"role": old.Type}, -1)
	}
	h.clients[client.ID] = client
	h.mu.Unlock()
	metrics.AddGauge(metrics.WSConnectionsActive, metrics.Labels{"role": client.Type}, 1)
	log.Printf("ws: client %s registered (%s)", client.ID, client.Type)

	if old != nil && old != client {
		// M7: the displaced connection is closed outside the lock, so its stale
		// metrics and heartbeats stop feeding the hub instead of waiting for the
		// next read deadline to kill them.
		log.Printf("ws: duplicate connection for %s, closing the older one", client.ID)
		old.Conn.Close(websocket.StatusPolicyViolation, "superseded by newer connection")
	}
}

// deliverOnAdmit tells an accepted connection, and whoever it pairs with, what
// the new connection implies: a viewer attaching makes the exe switch to the
// framed protocol, an exe arriving for a session that already has a viewer makes
// it switch the same way, and an exe is told that this server takes frames as
// binary messages. It runs after `register`, because every question it asks is
// answered by the client map — including the question about the connection being
// admitted — and it cannot run any earlier, because it needs the sessions
// `ServeHTTP` looked up while authenticating.
func (h *Hub) deliverOnAdmit(client *Client, remoteSession, viewerSession *models.Session) {
	if viewerSession != nil {
		// The remote exe streams legacy JPEGs for the browser until a
		// viewer attaches; then it switches to the framed protocol.
		if out, err := json.Marshal(Message{Type: "viewer_attach", Payload: map[string]string{"session_id": viewerSession.ID}}); err == nil {
			// `sendRemoteExe` answers whether the exe is on this instance at
			// all; the answer used to be thrown away, so "the exe was told to
			// switch protocols" and "nobody was told anything" were the same
			// line of output — and the console has no way to tell an operator
			// that a session will stay on slow frames forever. It is logged,
			// not counted: this fires when a session cannot work at all, which
			// is an event to read, not a rate to chart.
			if !h.sendRemoteExe(client.DeviceKey, out) {
				log.Printf("ws: viewer_attach for session %s not delivered: no remote exe is connected for device %s", viewerSession.ID, client.DeviceKey)
			}
		}
	}
	if remoteSession != nil && h.hasViewer(remoteSession.ID) {
		if out, err := json.Marshal(Message{Type: "viewer_attach", Payload: map[string]string{"session_id": remoteSession.ID}}); err == nil {
			if !h.sendRemoteExe(client.DeviceKey, out) {
				log.Printf("ws: viewer_attach for session %s not delivered on exe connect: viewer is attached but the exe is not registered for device %s", remoteSession.ID, client.DeviceKey)
			}
		}
	}

	if remoteSession != nil {
		// Tell the exe this server accepts binary frame messages; exes
		// fall back to HTTP frame upload until they hear it, so a newer
		// exe never streams into an older server that would drop frames.
		// The drop is counted: a missed announcement is slower frames,
		// which is otherwise invisible from outside the process.
		if msg, err := json.Marshal(Message{Type: "binary_frames"}); err == nil {
			h.trySend(client, metrics.WSSendBinaryFrames, msg)
		}
	}
}

// BroadcastMessage sends a message to all connected clients across all instances.
func (h *Hub) BroadcastMessage(msgType string, payload interface{}) {
	msg := Message{Type: msgType, Payload: payload}
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("ws: failed to marshal message: %v", err)
		return
	}
	select {
	case h.broadcast <- data:
	default:
		// Local buffer full: publish directly to Redis (other instances
		// still get it), or count the drop when Redis is absent (M8).
		//
		// Both branches are counted, and counted differently, because they
		// are different incidents: `ws.broadcast.fallback` is this instance
		// degrading to the direct-publish path while the fleet still hears
		// the message; `ws.broadcast.full` is the message simply gone. A
		// single "drops" number cannot tell an operator which one they have.
		if h.redis != nil {
			metrics.Inc(metrics.WSBroadcastFallback)
			env, err := json.Marshal(RemoteBroadcast{Src: h.instanceID, Data: data})
			if err == nil {
				perr := h.redis.Publish("ws:broadcast", env)
				redisResult(perr)
				if perr != nil {
					logThrottled(throttleRedis, "ws: failed to publish broadcast: %v", perr)
				}
			} else {
				log.Printf("ws: failed to marshal broadcast envelope: %v", err)
			}
		} else {
			h.dropLogged(metrics.WSBroadcastFull, "ws: broadcast queue full, dropping %s message", msgType)
		}
	}
}

// SendToDevice sends a message to a specific device by its device key.
// If the device is not on this instance, it publishes to Redis.
func (h *Hub) SendToDevice(deviceKey string, msgType string, payload interface{}) error {
	msg := Message{Type: msgType, Payload: payload}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	// Session messages (input, quality) prefer the per-session
	// remote-control executable when it is connected: it owns capture
	// and input during the session. The agent connection is the
	// fallback and also receives stream/reboot/maintenance messages.
	// session_end is delivered to both: the exe must stop streaming and
	// the agent must clear its own session state so the next
	// session_start is not ignored as "already active".
	h.mu.RLock()
	clients := make([]*Client, 0, 2)
	if client, ok := h.clients["remote:"+deviceKey]; ok {
		clients = append(clients, client)
	}
	_, haveRemote := h.clients["remote:"+deviceKey]
	deviceClient, haveDevice := h.clients["device:"+deviceKey]
	// Input goes to the exe alone when it is connected: the agent
	// service runs in Session 0, where SendInput fails with "Access is
	// denied". Other messages (quality, session_end) still reach the
	// agent so it keeps its own session state in step.
	if haveDevice && !(haveRemote && msgType == "input") {
		clients = append(clients, deviceClient)
	}
	h.mu.RUnlock()

	if len(clients) > 0 {
		delivered := false
		for _, client := range clients {
			if h.trySend(client, metrics.WSSendDevice, data) {
				delivered = true
			}
		}
		if delivered {
			return nil
		}
		// The caller logs this (patching does, for a unit that is offline);
		// the counter says how often, which is the part a log line cannot
		// carry.
		return fmt.Errorf("device %s send buffer full", deviceKey)
	}
	clientID := "device:" + deviceKey

	// Device not on this instance. In distributed mode, verify it is
	// connected to *some* instance via the presence key before claiming
	// delivery (H2) — publishing to Redis for a device connected nowhere
	// used to report false success.
	if h.redis != nil {
		if h.redis.Get != nil {
			var v string
			if err := h.redis.Get(devicePresenceKey(deviceKey), &v); err != nil || v == "" {
				return fmt.Errorf("device %s not connected", deviceKey)
			}
		}
		remoteMsg := RemoteMessage{Target: clientID, Data: data}
		remoteData, err := json.Marshal(remoteMsg)
		if err != nil {
			return err
		}
		if err := h.redis.Publish("ws:targeted", remoteData); err != nil {
			redisResult(err)
			return fmt.Errorf("failed to publish targeted message: %w", err)
		}
		redisResult(nil)
		return nil
	}

	return fmt.Errorf("device %s not connected", deviceKey)
}

// SendToUser sends a message to a specific user by their user ID.
// If the user is not on this instance, it publishes to Redis.
func (h *Hub) SendToUser(userID string, msgType string, payload interface{}) error {
	clientID := "user:" + userID
	msg := Message{Type: msgType, Payload: payload}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	if clients := h.clientsFor(clientID); len(clients) > 0 {
		delivered := false
		for _, client := range clients {
			if h.trySend(client, metrics.WSSendUser, data) {
				delivered = true
			}
		}
		if delivered {
			return nil
		}
		return fmt.Errorf("user %s send buffer full", userID)
	}

	// User not on this instance, publish to Redis
	if h.redis != nil {
		remoteMsg := RemoteMessage{Target: clientID, Data: data}
		remoteData, err := json.Marshal(remoteMsg)
		if err != nil {
			return err
		}
		if err := h.redis.Publish("ws:targeted", remoteData); err != nil {
			redisResult(err)
			return fmt.Errorf("failed to publish targeted message: %w", err)
		}
		redisResult(nil)
		return nil
	}

	return fmt.Errorf("user %s not connected", userID)
}

// RemoteMessage is a message sent to a specific client on another instance.
type RemoteMessage struct {
	Target string `json:"target"`
	Data   []byte `json:"data"`
}

// RemoteBroadcast wraps a broadcast for cross-instance delivery. Src lets
// the originating instance suppress its own loopback (M8).
type RemoteBroadcast struct {
	Src  string `json:"src"`
	Data []byte `json:"data"`
}

// devicePresenceKey is the Redis key marking a device as connected to some
// instance. The value is the connection's unique ID; the owner refreshes it
// while alive and deletes it (compare-and-delete) on disconnect (H2).
func devicePresenceKey(deviceKey string) string {
	return "ws:device:" + deviceKey
}

// IsDeviceConnected checks if a device is currently connected, locally or
// (in distributed mode) to another instance via the presence key (H2).
func (h *Hub) IsDeviceConnected(deviceKey string) bool {
	clientID := "device:" + deviceKey
	h.mu.RLock()
	_, ok := h.clients[clientID]
	h.mu.RUnlock()
	if ok {
		return true
	}
	if h.redis != nil && h.redis.Get != nil {
		var v string
		if err := h.redis.Get(devicePresenceKey(deviceKey), &v); err == nil && v != "" {
			return true
		}
	}
	return false
}

// ServeHTTP handles a WebSocket upgrade and manages the client connection.
func (h *Hub) ServeHTTP(c *gin.Context, store *store.Store, jwtAuth *auth.JWTAuth) {
	// C5: the credential travels in the Sec-WebSocket-Protocol list, not
	// in the query string (query strings end up in access logs, proxy
	// logs, and the Referer header). Clients propose
	// "ourway-auth, <credential>" where credential is a device key or a
	// user access token.
	credential, role := wsCredential(c)
	isRemote, isViewer := role == "remote", role == "viewer"
	if credential == "" {
		c.JSON(400, gin.H{"error": "provide a credential via Sec-WebSocket-Protocol: ourway-auth, <device key or token>"})
		return
	}

	// C5: restrict origins. Browsers must connect from the configured web
	// origin (or same-origin, or local dev); agent connections send no
	// Origin header and are unaffected.
	if origin := c.GetHeader("Origin"); origin != "" && !h.originAllowed(origin, c) {
		c.JSON(403, gin.H{"error": "origin not allowed"})
		return
	}

	var clientID string
	var clientType string
	var deviceKey string
	// remoteSession is set for a remote exe authenticated with a
	// per-session token; only those connections may stream frames.
	var remoteSession *models.Session
	// viewerSession is set for a native viewer; it may only talk to
	// this session's device.
	var viewerSession *models.Session

	if claims, err := jwtAuth.ValidateToken(credential); err == nil {
		// User (browser) connection: registered under the user's stable
		// ID (not the rotating JWT) so messages can be targeted by user ID.
		clientType = "user"
		// Browsers may hold several connections at once (tabs, the device
		// page plus its session viewer). Each gets its own unique ID so one
		// never supersedes another; messages for the user fan out to all
		// (see clientsFor).
		clientID = "user:" + claims.UserID + "#" + uuid.NewString()
	} else if sess, err := store.Sessions.GetLiveByTokenHash(models.HashRemoteToken(credential)); isRemote && err == nil {
		// The remote-control exe authenticates with a per-session token
		// (not the device key) and registers under the device's remote
		// ID so it coexists with the agent's own connection.
		dev, derr := store.Devices.GetByID(sess.DeviceID)
		if derr != nil {
			c.JSON(401, gin.H{"error": "invalid session token"})
			return
		}
		deviceKey = dev.DeviceKey
		clientType = "remote"
		clientID = "remote:" + dev.DeviceKey
		remoteSession = sess
	} else if sess, err := store.Sessions.GetLiveByViewerTokenHash(models.HashRemoteToken(credential)); isViewer && err == nil {
		dev, derr := store.Devices.GetByID(sess.DeviceID)
		if derr != nil {
			c.JSON(401, gin.H{"error": "invalid session token"})
			return
		}
		deviceKey = dev.DeviceKey
		clientType = "viewer"
		clientID = "viewer:" + sess.ID
		viewerSession = sess
	} else if _, err := store.Devices.GetByKey(credential); !isViewer && err == nil {
		// Reject unknown device keys before accepting the connection.
		// A device key with the remote marker is still accepted for
		// exes older than the per-session token; the agent's own
		// connection is never superseded by it.
		deviceKey = credential
		if isRemote {
			clientType = "remote"
			clientID = "remote:" + credential
		} else {
			clientType = "device"
			clientID = "device:" + credential
		}
	} else {
		c.JSON(401, gin.H{"error": "invalid token or device key"})
		return
	}

	conn, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{
		// Origin authorization is enforced above by originAllowed (the
		// WS_ORIGINS allow-list, same-host, local dev, WEB_URL). The library's
		// own check is switched off rather than duplicated: OriginPatterns are
		// matched with filepath.Match, where ".*" is a literal dot followed by
		// anything, so a single-label origin like "localhost:3100" matched
		// nothing and every browser on localhost was refused with 403 even when
		// WS_ORIGINS listed it. Two matchers with different grammars for one
		// policy is the bug; originAllowed is the policy.
		InsecureSkipVerify: true,
		Subprotocols:       []string{"ourway-auth"},
	})
	if err != nil {
		log.Printf("ws: accept failed: %v", err)
		c.JSON(400, gin.H{"error": "websocket accept failed"})
		return
	}

	if remoteSession != nil {
		// Frames arrive as binary messages; the default 32 KiB read
		// limit would reject nearly every JPEG.
		conn.SetReadLimit(maxFrameBytes)
	}

	if viewerSession != nil {
		conn.SetReadLimit(maxViewerMsgBytes)
	}

	client := &Client{
		ID:        clientID,
		Type:      clientType,
		DeviceKey: deviceKey,
		Conn:      conn,
		SendCh:    make(chan []byte, 100),
	}
	if viewerSession != nil {
		client.BinCh = make(chan []byte, 4)
	}

	// The connection is part of the hub before anything else this handler still
	// has to do: see `register` for why the position is the point.
	h.register(client)

	// Ensure the stale-device reaper is running (no-op after the first start)
	if clientType == "device" {
		h.startReaper(store)
	}

	// H2: cross-instance presence. The connection claims a per-device key
	// in Redis (refreshed while alive, compare-and-deleted on
	// disconnect) so IsDeviceConnected/SendToDevice work when the device
	// sits on another instance.
	connID := ""
	var presenceStop chan struct{}
	if clientType == "device" && deviceKey != "" && h.redis != nil && h.redis.SetEX != nil {
		connID = h.instanceID + "-" + uuid.New().String()
		if err := h.redis.SetEX(devicePresenceKey(deviceKey), connID, 90*time.Second); err != nil {
			redisResult(err)
			logThrottled(throttleRedis, "ws: failed to set device presence: %v", err)
		} else {
			redisResult(nil)
		}
		presenceStop = make(chan struct{})
		defer close(presenceStop)
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-presenceStop:
					return
				case <-t.C:
					if err := h.redis.SetEX(devicePresenceKey(deviceKey), connID, 90*time.Second); err != nil {
						redisResult(err)
						logThrottled(throttleRedis, "ws: failed to refresh device presence: %v", err)
					} else {
						redisResult(nil)
					}
				}
			}
		}()
	}

	h.deliverOnAdmit(client, remoteSession, viewerSession)
	defer func() {
		h.mu.RLock()
		current := h.clients[clientID] == client
		h.mu.RUnlock()
		h.unregister <- client
		if viewerSession != nil {
			if out, err := json.Marshal(Message{Type: "viewer_detach", Payload: map[string]string{"session_id": viewerSession.ID}}); err == nil {
				h.sendRemoteExe(deviceKey, out)
			}
			// The viewer holds the session: closing it ends the session
			// (unless a newer viewer connection replaced this one).
			if current {
				h.endSessionForViewer(store, viewerSession, deviceKey)
			}
			conn.Close(websocket.StatusNormalClosure, "closing")
			return
		}
		if clientType == "remote" {
			// The remote-control exe leaving must not affect device
			// presence: the agent's connection owns that.
			return
		}
		if clientType == "device" && deviceKey != "" {
			// Only write "offline" if this connection is still the
			// registered one; the old conn's teardown must not knock a
			// newer conn for the same key offline (H2).
			h.mu.RLock()
			current := h.clients[clientID] == client
			h.mu.RUnlock()
			if current {
				h.clearDevicePresence(deviceKey, connID)
				// The device's client is going away: mark it offline so
				// presence reflects reality (the next heartbeat can then
				// fire device_online).
				if dev, err := store.Devices.GetByKey(deviceKey); err == nil {
					dev.Status = "offline"
					if err := store.Devices.Update(dev); err != nil {
						log.Printf("ws: failed to mark device offline: %v", err)
					}
				}
			}
		}
		conn.Close(websocket.StatusNormalClosure, "closing")
	}()

	// H1: the server pings every connection. Browsers and the agent
	// answer pings automatically at the protocol level, so a blackholed
	// peer is detected and torn down without relying on either client to
	// keep the link alive.
	pingStop := make(chan struct{})
	defer close(pingStop)
	go func() {
		t := time.NewTicker(40 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-pingStop:
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := conn.Ping(pctx)
				cancel()
				if err != nil {
					conn.Close(websocket.StatusInternalError, "ping failed")
					return
				}
			}
		}
	}()

	// Sender goroutine. Each write gets its own timeout so a blackholed
	// connection (e.g. a sleeping laptop) can't block the writer forever.
	// On write failure we close the conn so the read loop unblocks and the
	// deferred unregister runs.
	go func() {
		for {
			var data []byte
			msgType := websocket.MessageText
			select {
			case d, ok := <-client.SendCh:
				if !ok {
					return
				}
				data = d
			case d := <-client.BinCh: // nil (never ready) unless a viewer
				data, msgType = d, websocket.MessageBinary
			}
			writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := conn.Write(writeCtx, msgType, data)
			cancel()
			if err != nil {
				conn.Close(websocket.StatusInternalError, "write failed")
				return
			}
		}
	}()

	// Receiver loop
	ctx := c.Request.Context()
	var fs frameState
	for {
		// Devices are expected to send a 15s heartbeat; drop a device
		// connection that goes silent for 60s (e.g. blackholed peer) so the
		// client goroutines don't leak. User (browser) connections are
		// receive-only except for the 30s app-level ping (H1); the 120s
		// read deadline (restarted by every successful read) is a safety
		// net for a blackholed peer.
		readCtx := ctx
		var cancelRead context.CancelFunc
		switch clientType {
		case "device":
			readCtx, cancelRead = context.WithTimeout(ctx, 60*time.Second)
		case "user", "remote", "viewer":
			readCtx, cancelRead = context.WithTimeout(ctx, 120*time.Second)
		}
		msgType, data, err := conn.Read(readCtx)
		if cancelRead != nil {
			cancelRead()
		}
		if err != nil {
			return
		}

		// Binary messages from the remote exe are raw JPEG frames.
		if msgType == websocket.MessageBinary {
			if remoteSession != nil && clientType == "remote" {
				if isFramedFrame(data) {
					// Framed protocol for the native viewer.
					if !h.sessionLive(store, remoteSession, &fs, true) {
						conn.Close(websocket.StatusPolicyViolation, "session ended")
						return
					}
					h.relayRichFrame(remoteSession, data)
				} else if !h.relayRemoteFrame(store, remoteSession, &fs, data) {
					conn.Close(websocket.StatusPolicyViolation, "session ended")
					return
				}
			}
			continue
		}

		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		// Route messages based on client type
		switch clientType {
		case "device":
			h.handleDeviceMessage(client, msg, store, deviceKey)
		case "viewer":
			h.handleViewerMessage(client, viewerSession, data)
			// A session ended from elsewhere must close the viewer.
			if !h.sessionLive(store, viewerSession, &fs, false) {
				conn.Close(websocket.StatusPolicyViolation, "session ended")
				return
			}
		case "remote", "user":
			if remoteSession != nil && msg.Type != "ping" {
				h.handleRemoteTextMessage(remoteSession, data)
			}
			// H1: browsers cannot initiate protocol-level pings, so the
			// web client sends an app-level ping every 30 s; answer with a
			// pong to keep the read deadline fresh on receive-only
			// dashboard connections.
			if msg.Type == "ping" {
				if pong, err := json.Marshal(Message{Type: "pong"}); err == nil {
					h.trySend(client, metrics.WSSendPong, pong)
				}
			}
		}
	}
}

// maxFrameBytes bounds one binary frame from the remote exe (matches
// the 10 MB limit on the HTTP frame endpoint).
const maxFrameBytes = 10 << 20

// frameState is per-connection bookkeeping for relayRemoteFrame.
type frameState struct {
	checked time.Time
}

// sessionLive reports whether the session is still pending or active,
// re-reading the row at most every 2 s (not per message). It flips
// pending -> active when activate is set (frame paths only).
func (h *Hub) sessionLive(store *store.Store, sess *models.Session, fs *frameState, activate bool) bool {
	if time.Since(fs.checked) <= 2*time.Second {
		return true
	}
	cur, err := store.Sessions.GetByID(sess.ID)
	if err != nil || (cur.Status != "pending" && cur.Status != "active") {
		return false
	}
	if activate && cur.Status == "pending" {
		cur.Status = "active"
		if err := store.Sessions.Update(cur); err != nil {
			log.Printf("ws: failed to mark session %s active: %v", cur.ID, err)
		}
	}
	fs.checked = time.Now()
	return true
}

// relayRemoteFrame forwards one JPEG frame from a remote exe to the
// session owner's browser, like POST /api/sessions/:id/frame. The
// session row is re-read at most every 2 s (not per frame) to flip
// pending -> active on the first frame and to notice that the session
// ended. It returns false when the session is no longer live and the
// connection should be closed.
func (h *Hub) relayRemoteFrame(store *store.Store, sess *models.Session, fs *frameState, jpeg []byte) bool {
	if len(jpeg) == 0 {
		return true
	}
	if !h.sessionLive(store, sess, fs, true) {
		return false
	}
	if h.hasViewer(sess.ID) {
		// Old exe (legacy JPEG) with a viewer attached: wrap it.
		h.sendViewerFrame(sess.ID, append([]byte{frameKindFull, 0}, jpeg...))
	}
	// Only the session owner receives frames.
	if err := h.SendToUser(sess.UserID, "session_frame", map[string]interface{}{
		"session_id": sess.ID,
		"device_id":  sess.DeviceID,
		"data":       base64.StdEncoding.EncodeToString(jpeg),
	}); err != nil {
		// The frame is gone, not delayed: the owner has no connection to
		// carry it, so the console shows a live session with a black
		// screen. Counted per frame and logged once per window — a session
		// at a few frames a second would otherwise write hundreds of lines
		// a minute about one disconnected technician.
		h.dropLogged(metrics.WSSessionFrameUnconnected, "ws: dropping frame for session %s: %v", sess.ID, err)
	}
	events.Publish("session_frame", map[string]interface{}{
		"session_id": sess.ID,
		"device_id":  sess.DeviceID,
	})
	return true
}

// wsCredential extracts the credential from the Sec-WebSocket-Protocol
// header (C5). Expected form: "ourway-auth, <credential>" for agents and
// browsers, or "ourway-auth, <credential>, remote" for the per-session
// remote-control executable, which connects with the device's key but
// must not supersede the agent's own connection, or "..., viewer" for
// the native viewer (the second result is the role marker).
func wsCredential(c *gin.Context) (credential, role string) {
	raw := c.GetHeader("Sec-WebSocket-Protocol")
	if raw == "" {
		return "", ""
	}
	parts := strings.Split(raw, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if len(parts) >= 2 && parts[0] == "ourway-auth" {
		if len(parts) >= 3 && (parts[2] == "remote" || parts[2] == "viewer") {
			return parts[1], parts[2]
		}
		return parts[1], ""
	}
	return "", ""
}

// originAllowed reports whether a browser Origin header may open a WS
// connection (C5). When an explicit allow-list (wsOrigins) is configured,
// only those hosts are accepted; otherwise we fall back to same-origin,
// local dev origins, and the configured web URL's host.
func (h *Hub) originAllowed(origin string, c *gin.Context) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if len(h.wsOrigins) > 0 {
		for _, o := range h.wsOrigins {
			if o == u.Host {
				return true
			}
		}
		return false
	}
	if u.Host == c.Request.Host {
		return true
	}
	if u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" {
		return true
	}
	if h.webURL != "" {
		if wu, err := url.Parse(h.webURL); err == nil && wu.Host != "" && wu.Host == u.Host {
			return true
		}
	}
	return false
}

// splitOrigins parses a comma-separated origin allow-list, trimming
// whitespace and dropping empty entries.
func splitOrigins(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// clearDevicePresence removes the device's presence key, but only if this
// connection still owns it (H2).
func (h *Hub) clearDevicePresence(deviceKey, connID string) {
	if h.redis == nil || connID == "" {
		return
	}
	if h.redis.Del == nil {
		return
	}
	if h.redis.Get != nil {
		var v string
		if err := h.redis.Get(devicePresenceKey(deviceKey), &v); err != nil {
			return
		}
		if v != connID {
			return
		}
	}
	_ = h.redis.Del(devicePresenceKey(deviceKey))
}

// startReaper launches a single background goroutine that marks devices
// offline when their last_seen is older than ~3x the agent heartbeat interval.
func (h *Hub) startReaper(store *store.Store) {
	h.reaperOnce.Do(func() {
		const reaperInterval = 30 * time.Second
		const staleAfter = 45 * time.Second // ~3x the 15s agent heartbeat
		stop := make(chan struct{})
		finished := make(chan struct{})
		h.watchForShutdown(stop)
		h.watchForExit(finished)
		go runReaper(store, reaperInterval, staleAfter, stop, finished)
	})
}

// runReaper is the reaper loop, kept out of the hub so a test can run it on its
// own clock and watch it leave. It is joinable — see `Close` for what that
// commits this loop to.
func runReaper(store *store.Store, interval, staleAfter time.Duration, stop, finished chan struct{}) {
	// Last act, after the last query: `Close` waits on this, so a caller that
	// owns `store` learns here that it is safe to close it.
	defer close(finished)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			markStaleDevices(store, staleAfter)
		}
	}
}

// markStaleDevices sweeps once: anything still marked online whose heartbeat went
// quiet longer than `staleAfter` is brought offline and announced, because a unit
// that stopped reporting is a unit an operator believes is watching something it
// is not.
//
// A stop signal exists because this loop writes. A copy of it that outlived its
// hub flipped a *later* fixture's devices offline and published `device_offline`
// into a later fixture's webhooks — and queried stores that had already been
// closed, which is the `sql: database is closed` line `server/api` was logging
// once per tick for the rest of the binary's life (see `Close`).
func markStaleDevices(store *store.Store, staleAfter time.Duration) {
	devices, err := store.Devices.ListAll()
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-staleAfter)
	for i := range devices {
		d := &devices[i]
		if d.Status == "online" && d.LastSeen.Before(cutoff) {
			d.Status = "offline"
			if err := store.Devices.Update(d); err != nil {
				log.Printf("ws: failed to mark stale device offline: %v", err)
				continue
			}
			log.Printf("ws: device %s marked offline (stale last_seen)", d.ID)
			events.Publish("device_offline", map[string]interface{}{
				"device_id": d.ID,
				"name":      d.Name,
			})
		}
	}
}

func (h *Hub) handleDeviceMessage(client *Client, msg Message, store *store.Store, deviceKey string) {
	switch msg.Type {
	case "heartbeat":
		// The ingest counters are counts, not rates: 2.5-2 divides two
		// snapshots by their sample times. This is the agent's primary path,
		// so a fleet that stops heartbeating shows up here first.
		metrics.Inc(metrics.IngestHeartbeatWS)
		dev, err := store.Devices.GetByKey(deviceKey)
		if err != nil {
			return
		}
		wasOffline := dev.Status == "offline"
		// Agents report their IPs in every heartbeat; refresh the stored
		// record when they change (registration only happens at install
		// time, so this is the only path that keeps them current). This
		// runs before UpdateLastSeen: Update saves the whole stale dev
		// snapshot, so doing it after would clobber the fresh last_seen.
		if p, ok := msg.Payload.(map[string]interface{}); ok {
			changed := false
			if ip, ok := p["private_ip"].(string); ok && ip != "" && ip != dev.PrivateIP {
				dev.PrivateIP = ip
				changed = true
			}
			if ip, ok := p["public_ip"].(string); ok && ip != "" && ip != dev.PublicIP {
				dev.PublicIP = ip
				changed = true
			}
			if changed {
				if err := store.Devices.Update(dev); err != nil {
					log.Printf("ws: heartbeat IP update failed: %v", err)
				}
			}
		}
		if err := store.Devices.UpdateLastSeen(dev.ID); err != nil {
			log.Printf("ws: heartbeat update failed: %v", err)
		}
		// Fully automatic agent updates: piggyback the server version on
		// the heartbeat path so a connected agent learns within one
		// heartbeat (15 s) that a newer build is available, without a
		// separate poll. The agent compares and self-updates.
		if ack, err := json.Marshal(Message{Type: "server_version", Payload: gin.H{
			"version":    config.Version,
			"git_commit": config.GitCommit,
		}}); err == nil {
			// Counted: an agent that never receives this stays on its old
			// build for a heartbeat longer, and until now nothing in the
			// process knew the answer had been dropped at all.
			h.trySend(client, metrics.WSSendServerVersion, ack)
		}
		if wasOffline {
			events.Publish("device_online", map[string]interface{}{
				"device_id": dev.ID,
				"name":      dev.Name,
			})
		}
	case "metrics":
		metrics.Inc(metrics.IngestMetricsWS)
		// C2: trust the connection's authenticated device key, not a key
		// declared in the payload (any agent could otherwise push metrics
		// for any other device).
		dev, err := store.Devices.GetByKey(deviceKey)
		if err != nil {
			return
		}
		payloadMap, ok := msg.Payload.(map[string]interface{})
		if !ok {
			return
		}
		// 2.2-1: the agent reports its own input/capture capability with each
		// sample. Take it from the payload (an older agent sends neither, and
		// the stored "unknown" stays).
		inputCap, _ := payloadMap["input_capability"].(string)
		captureSt, _ := payloadMap["capture_state"].(string)
		if inputCap != "" || captureSt != "" {
			if err := store.Devices.UpdateCapabilities(dev.ID, inputCap, captureSt); err != nil {
				log.Printf("ws: capability update failed for %s: %v", dev.ID, err)
			}
		}

		dataVal, ok := payloadMap["data"].(map[string]interface{})
		if !ok {
			return
		}
		mh := &models.MetricHistory{
			DeviceID:  dev.ID,
			Timestamp: time.Now(),
		}
		if v, ok := dataVal["cpu"].(float64); ok {
			mh.CPU = v
		}
		if v, ok := dataVal["ram"].(float64); ok {
			mh.RAM = v
		}
		if v, ok := dataVal["ram_used"].(float64); ok {
			mh.RAMUsed = uint64(v)
		}
		if v, ok := dataVal["ram_total"].(float64); ok {
			mh.RAMTotal = uint64(v)
		}
		if v, ok := dataVal["uptime"].(float64); ok {
			mh.Uptime = uint64(v)
		}
		// Calculate disk usage from disks array
		if disks, ok := dataVal["disks"].([]interface{}); ok && len(disks) > 0 {
			var totalDisk, usedDisk float64
			for _, d := range disks {
				if dm, ok := d.(map[string]interface{}); ok {
					totalDisk += toFloat(dm["total"])
					usedDisk += toFloat(dm["used"])
				}
			}
			mh.DiskTotal = uint64(totalDisk)
			mh.DiskUsed = uint64(usedDisk)
			if totalDisk > 0 {
				mh.DiskUsage = (usedDisk / totalDisk) * 100
			}
		}
		// Network totals
		if net, ok := dataVal["network"].(map[string]interface{}); ok {
			var netIn, netOut float64
			for _, ni := range net {
				if nm, ok := ni.(map[string]interface{}); ok {
					netIn += toFloat(nm["bytes_recv"])
					netOut += toFloat(nm["bytes_sent"])
				}
			}
			mh.NetIn = uint64(netIn)
			mh.NetOut = uint64(netOut)
		}
		if procs, ok := dataVal["top_processes"].([]interface{}); ok {
			mh.Processes = len(procs)
		}

		// M5: alert evaluation leaves the read path — the engine does its
		// own DB writes and a slow database must not stall heartbeats.
		select {
		case h.alertEval <- alertJob{
			metrics: models.Metrics{
				CPU:       mh.CPU,
				RAM:       mh.RAM,
				RAMUsed:   mh.RAMUsed,
				RAMTotal:  mh.RAMTotal,
				DiskUsage: mh.DiskUsage,
				DiskUsed:  mh.DiskUsed,
				DiskTotal: mh.DiskTotal,
				NetIn:     mh.NetIn,
				NetOut:    mh.NetOut,
				Uptime:    mh.Uptime,
				Processes: mh.Processes,
			},
			deviceID:   dev.ID,
			deviceName: dev.Name,
		}:
		default:
			// M10: count the drop instead of silently discarding it. This
			// one is the drop that matters most — an unmeasured sample is an
			// alert that did not fire — and the line that used to be here
			// was itself the log storm: a saturated queue logs for every
			// sample, which is every metrics frame from every unit.
			h.dropLogged(metrics.WSAlertQueueFull, "ws: alert evaluation queue full, dropping evaluation for device %s", dev.ID)
		}

		// Extract and save metrics to database
		if store.MetricHistory != nil {
			if err := store.MetricHistory.Insert(mh); err != nil {
				log.Printf("ws: failed to save metrics: %v", err)
			}
		}

		// Broadcast in the REST shape ({device_id, device, metrics})
		// the web client's flatten() expects, not the raw agent payload
		h.BroadcastMessage("metrics", map[string]interface{}{
			"device_id": dev.ID,
			"device":    dev.Name,
			"metrics": map[string]interface{}{
				"cpu":        mh.CPU,
				"ram":        mh.RAM,
				"ram_used":   mh.RAMUsed,
				"ram_total":  mh.RAMTotal,
				"disk_usage": mh.DiskUsage,
				"disk_used":  mh.DiskUsed,
				"disk_total": mh.DiskTotal,
				"net_in":     mh.NetIn,
				"net_out":    mh.NetOut,
				"uptime":     mh.Uptime,
				"processes":  mh.Processes,
			},
		})
		_ = store.Devices.UpdateLastSeen(dev.ID)
	case "status":
		h.BroadcastMessage("status", msg.Payload)
	}
}
