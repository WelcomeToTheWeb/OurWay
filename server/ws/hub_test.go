package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"nhooyr.io/websocket"

	"ourway/server/auth"
	"ourway/server/models"
	"ourway/server/store"
)

// hopBudget is how long any one hop in this package is allowed to take: a dial,
// a write, a read, or one lap of a poll-until-the-store-looks-right loop.
//
// It is generous on purpose. `go test ./...` runs the packages in parallel, and
// these hops are real WebSocket round-trips through a hub goroutine: on a loaded
// CI box a scheduler can starve the hub's loop while every other package is
// compiling and racing. A tight deadline reads as "the relay is slow" when
// nothing is wrong with the relay, and a test that fails under load and passes on
// re-run teaches people to ignore the suite.
//
// 20 s was starved on an 8-core box running `go -C server test -race ./...` with
// the 2.4-5 threshold suite added to the parallel load: the hop was late, the
// relay was correct. The budget covers a scheduler that starves the hub for the
// length of a package's compile, not just a context switch. What these tests
// assert is which frames reach which socket, never how fast a saturated hub is.
//
// One constant, no literals. This is buglist.md L13: the entry was written about
// a "tight 5 s deadline" in `viewer_test.go`, the read and write budgets were
// widened twice, and the test still failed on CI — because the *dial* and the
// shared `dialAgent`/`wsSend` helpers each kept their own hard-coded 5 s. A
// deadline that survives as a magic number in nine places is nine places to
// forget. Anything that measures something other than one hop states its own
// window at the call — `scale_test.go`'s 30 s is a ceiling on a 25-device
// fan-out, not on a hop, and stays as it is.
const hopBudget = 60 * time.Second

// setupHubTest spins a fresh in-memory SQLite store and an HTTP server whose
// /ws route is served by a plain (non-distributed) hub.
func setupHubTest(t *testing.T) (*httptest.Server, *store.Store, *Hub) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open in-memory SQLite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	st, err := store.NewWithDB(db)
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	jwtAuth := auth.NewJWTAuth("test-secret-key")
	hub := NewHub("http://localhost:3000", "")
	router := gin.New()
	router.GET("/ws", func(c *gin.Context) {
		hub.ServeHTTP(c, st, jwtAuth)
	})
	ts := httptest.NewServer(router)
	t.Cleanup(func() {
		ts.Close()
		sqlDB, _ := db.DB()
		if sqlDB != nil {
			sqlDB.Close()
		}
	})
	// Registered after the cleanup above, so it runs before it (cleanups are
	// last-in-first-out): the hub's loops stop before this test's SQLite file is
	// closed and its directory removed. A fixture that serves a WebSocket
	// connection starts the stale-device reaper, and a reaper left running keeps
	// querying a closed database (`sql: database is closed`, once per tick) and
	// marks other fixtures' devices offline on its way out. See `Close`.
	t.Cleanup(hub.Close)
	return ts, st, hub
}

// addDevice inserts a device and returns its key.
func addDevice(t *testing.T, st *store.Store, name, key string) *models.Device {
	t.Helper()
	dev := &models.Device{
		ID:        name + "-id",
		Name:      name,
		Hostname:  name,
		OS:        "linux",
		Arch:      "amd64",
		Status:    "online",
		DeviceKey: key,
	}
	if err := st.Devices.Create(dev); err != nil {
		t.Fatalf("failed to create device %s: %v", name, err)
	}
	return dev
}

// dialAgent opens a device WebSocket connection authenticated with key,
// returning the raw conn plus a writer/reader pair.
func dialAgent(t *testing.T, tsURL, key string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(tsURL, "http") + "/ws"
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"ourway-auth", key},
	})
	if err != nil {
		t.Fatalf("agent dial failed: %v", err)
	}
	t.Cleanup(func() {
		conn.Close(websocket.StatusNormalClosure, "test done")
	})
	return conn
}

// waitRegistered waits until the hub has filed a connection whose handshake the
// test has already completed.
//
// The dial returning is not that moment, and never was: `websocket.Accept`
// writes and flushes the 101 response before the handler is told it succeeded,
// so the client is always ahead of the server by however long the rest of the
// handler takes. What the fix to that flake changed is the size of the gap
// (registration is now the first thing done to a connection, instead of coming
// after the reaper start and a Redis round trip), not the fact that there is
// one. `TestHubSendToDevice` asserted the server-side fact the instant its dial
// returned and failed in CI at 0.01s (run 47251841802); waiting for the fact,
// with a budget that fails loudly when the fact never becomes true, is the
// honest assertion. The budget is wide by the measurement — the wait has never
// been seen to cost more than a few milliseconds — so a run that spends all of
// it means the handler is wedged, which deserves its own failure.
func waitRegistered(t *testing.T, hub *Hub, id string) {
	t.Helper()
	const budget = 2 * time.Second
	deadline := time.Now().Add(budget)
	for !hubHas(hub, id) {
		if time.Now().After(deadline) {
			t.Fatalf("the hub had not registered %s within %s of its handshake completing", id, budget)
		}
		time.Sleep(time.Millisecond)
	}
}

// hubHas reports whether the hub can currently route to an identity. The tests
// ask it the way `SendToDevice` does, by the ID the connection claimed.
func hubHas(hub *Hub, id string) bool {
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	return hub.clients[id] != nil
}

// wsSend writes a Message envelope as JSON.
func wsSend(t *testing.T, conn *websocket.Conn, msgType string, payload interface{}) {
	t.Helper()
	data, err := json.Marshal(Message{Type: msgType, Payload: payload})
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write %s failed: %v", msgType, err)
	}
}

// readUntil reads messages until one matches pred or the timeout elapses.
//
// On failure it reports what *did* arrive, which the old message could not. This
// package's one intermittent failure dies in exactly this helper with
//
//	read failed waiting for message: failed to get reader: use of closed network connection
//
// after almost exactly `hopBudget`, which reads like the peer hung up. It is not
// distinguishable from a read that simply never received its message: when the
// read context expires, coder/websocket tears the local socket down and the
// reader reports *that*, not the deadline. So the message that has been printing
// for weeks supports both theories and settles neither.
//
// Elapsed time plus the list of message types that did arrive separates them: a
// timeout at hopBudget having received nothing means the hub never delivered it,
// and a short elapsed time with a real close means something closed the socket.
// Either way the next CI run says something, which is more than the last one did.
func readUntil(t *testing.T, conn *websocket.Conn, timeout time.Duration, pred func(Message) bool) *Message {
	t.Helper()
	start := time.Now()
	deadline := start.Add(timeout)
	var saw string
	var seen int
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		typ, data, err := conn.Read(ctx)
		expired := ctx.Err() == context.DeadlineExceeded
		cancel()
		if err != nil {
			said := "having received nothing at all"
			if seen > 0 {
				said = "having received " + fmt.Sprintf("%d", seen) + " message(s): " + saw
			}
			where := "after " + time.Since(start).Round(time.Millisecond).String() + ", " + said
			if expired {
				t.Fatalf("no matching message %v. Still connected when the budget ran out, so the message was never sent or never queued: %v", where, err)
			}
			t.Fatalf("read failed %v: %v", where, err)
		}
		if typ == websocket.MessageBinary {
			seen++
			saw += "binary "
			continue
		}
		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			seen++
			saw += "<unparsable> "
			continue
		}
		seen++
		saw += msg.Type + " "
		if pred(msg) {
			return &msg
		}
	}
}

// metricsPayload is the agent's metrics frame shape. device_key in the
// payload is the spoofing vector this suite guards against (C2).
func metricsPayload(spoofedKey string, cpu float64) map[string]interface{} {
	return map[string]interface{}{
		"device_key": spoofedKey,
		"data": map[string]interface{}{
			"cpu":       cpu,
			"ram":       55.5,
			"ram_used":  8.0 * 1024 * 1024 * 1024,
			"ram_total": 16.0 * 1024 * 1024 * 1024,
			"uptime":    3600.0,
			"disks": []interface{}{
				map[string]interface{}{"total": 1000.0, "used": 250.0},
			},
			"network": map[string]interface{}{
				"eth0": map[string]interface{}{"bytes_recv": 100.0, "bytes_sent": 50.0},
			},
			"top_processes": []interface{}{map[string]interface{}{}, map[string]interface{}{}},
		},
	}
}

func TestHubMetricsUseConnectionIdentity(t *testing.T) {
	ts, st, hub := setupHubTest(t)
	go hub.Run()
	victim := addDevice(t, st, "victim", "victim-key")
	attacker := addDevice(t, st, "attacker", "attacker-key")

	conn := dialAgent(t, ts.URL, attacker.DeviceKey)
	// The spoofed payload names the victim; the hub must still record
	// against the connection's device (C2 regression guard).
	wsSend(t, conn, "metrics", metricsPayload(victim.DeviceKey, 88.8))

	readUntil(t, conn, hopBudget, func(m Message) bool {
		return m.Type == "metrics"
	})

	// The attacker's record must hold the frame; the victim's must not.
	got, err := st.MetricHistory.QueryLatestByDevice(attacker.ID)
	if err != nil {
		t.Fatalf("no metrics recorded for attacker device: %v", err)
	}
	if got.CPU != 88.8 {
		t.Errorf("expected attacker CPU 88.8, got %v", got.CPU)
	}
	if v, err := st.MetricHistory.QueryLatestByDevice(victim.ID); err == nil {
		t.Errorf("victim device unexpectedly received metrics (CPU=%v) via spoofed device_key", v.CPU)
	}

	// The broadcast carries the connection's device identity, not the
	// payload's. Verified below via the dedicated broadcast-shape test.
}

func TestHubMetricsBroadcastShape(t *testing.T) {
	ts, st, hub := setupHubTest(t)
	go hub.Run()
	dev := addDevice(t, st, "webdev", "webdev-key")
	agentConn := dialAgent(t, ts.URL, dev.DeviceKey)

	// The hub broadcasts metrics to all connected clients, including the
	// device connections themselves, so the sending agent observes its own
	// frame echoed in the REST broadcast shape.
	wsSend(t, agentConn, "metrics", metricsPayload(dev.DeviceKey, 12.5))
	msg := readUntil(t, agentConn, hopBudget, func(m Message) bool {
		return m.Type == "metrics"
	})
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		t.Fatalf("metrics broadcast payload not an object: %T", msg.Payload)
	}
	if payload["device_id"] != dev.ID {
		t.Errorf("expected broadcast device_id %q, got %v", dev.ID, payload["device_id"])
	}
	metrics, ok := payload["metrics"].(map[string]interface{})
	if !ok {
		t.Fatalf("metrics broadcast missing metrics object: %v", payload)
	}
	if metrics["cpu"] != 12.5 {
		t.Errorf("expected broadcast cpu 12.5, got %v", metrics["cpu"])
	}
	if metrics["disk_usage"] != 25.0 {
		t.Errorf("expected broadcast disk_usage 25.0, got %v", metrics["disk_usage"])
	}
	if metrics["processes"] != 2.0 {
		t.Errorf("expected broadcast processes 2, got %v", metrics["processes"])
	}
}

func TestHubUnknownDeviceKeyRejected(t *testing.T) {
	ts, _, hub := setupHubTest(t)
	go hub.Run()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"ourway-auth", "not-a-real-key"},
	})
	if err == nil {
		t.Fatal("dial with unknown device key unexpectedly succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		got := "nil response"
		if resp != nil {
			got = fmt.Sprintf("status %d", resp.StatusCode)
		}
		t.Errorf("expected 401 for unknown device key, got %s", got)
	}
}

func TestHubCredentialExtraction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name   string
		header string
		want   string
		role   string
	}{
		{"well formed", "ourway-auth, device-key-123", "device-key-123", ""},
		{"extra whitespace", "  ourway-auth ,   device-key-123  ", "device-key-123", ""},
		{"remote role", "ourway-auth, device-key-123, remote", "device-key-123", "remote"},
		{"remote role whitespace", "  ourway-auth , key ,  remote ", "key", "remote"},
		{"unknown third element", "ourway-auth, key, other", "key", ""},
		{"missing credential", "ourway-auth", "", ""},
		{"wrong protocol", "other-auth, key", "", ""},
		{"viewer role", "ourway-auth, tok, viewer", "tok", "viewer"},
		{"empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/ws", nil)
			c.Request.Header.Set("Sec-WebSocket-Protocol", tt.header)
			got, role := wsCredential(c)
			if got != tt.want || role != tt.role {
				t.Errorf("wsCredential(%q) = (%q, %q), want (%q, %q)", tt.header, got, role, tt.want, tt.role)
			}
		})
	}
}

func TestHubOriginAllowList(t *testing.T) {
	h := NewHub("", "allowed.example.com, other.example.com")
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/ws", nil)
	c.Request.Host = "api.example.com"
	tests := []struct {
		origin string
		want   bool
	}{
		{"https://allowed.example.com", true},
		{"https://other.example.com", true},
		{"https://evil.example.com", false},
		{"https://allowed.example.com.evil.com", false},
		{"not a url", false},
	}
	for _, tt := range tests {
		if got := h.originAllowed(tt.origin, c); got != tt.want {
			t.Errorf("originAllowed(%q) = %v, want %v", tt.origin, got, tt.want)
		}
	}
}

func TestHubOriginDefaultSameOrigin(t *testing.T) {
	h := NewHub("http://localhost:3000", "")
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/ws", nil)
	c.Request.Host = "api.example.com"
	tests := []struct {
		origin string
		host   string
		want   bool
	}{
		{"https://api.example.com", "api.example.com", true},
		{"http://localhost:3000", "api.example.com", true},
		{"http://localhost:5173", "api.example.com", true},
		{"https://api.example.com.evil.com", "api.example.com", false},
	}
	for _, tt := range tests {
		c.Request.Host = tt.host
		if got := h.originAllowed(tt.origin, c); got != tt.want {
			t.Errorf("originAllowed(origin=%q, host=%q) = %v, want %v", tt.origin, tt.host, got, tt.want)
		}
	}
}

func TestHubSendToDevice(t *testing.T) {
	ts, st, hub := setupHubTest(t)
	go hub.Run()
	dev := addDevice(t, st, "target", "target-key")
	_ = ts
	conn := dialAgent(t, ts.URL, dev.DeviceKey)

	waitRegistered(t, hub, "device:target-key")
	if !hub.IsDeviceConnected(dev.DeviceKey) {
		t.Fatal("the hub registered the connection and still reports the device offline")
	}
	if err := hub.SendToDevice(dev.DeviceKey, "ping", nil); err != nil {
		t.Fatalf("SendToDevice failed: %v", err)
	}
	readUntil(t, conn, hopBudget, func(m Message) bool {
		return m.Type == "ping"
	})
	if err := hub.SendToDevice("no-such-key", "ping", nil); err == nil {
		t.Error("expected error sending to unregistered device")
	}
}

func TestHubHeartbeatUpdatesDeviceAndIPs(t *testing.T) {
	ts, st, hub := setupHubTest(t)
	go hub.Run()
	dev := addDevice(t, st, "hbdev", "hb-key")
	conn := dialAgent(t, ts.URL, dev.DeviceKey)

	before := time.Now()
	wsSend(t, conn, "heartbeat", map[string]interface{}{
		"private_ip": "10.0.0.99",
		"public_ip":  "203.0.113.7",
	})
	// Heartbeats do not broadcast; poll the store for the update.
	deadline := time.Now().Add(hopBudget)
	for time.Now().Before(deadline) {
		got, err := st.Devices.GetByKey("hb-key")
		if err == nil && got.PrivateIP == "10.0.0.99" && got.PublicIP == "203.0.113.7" && !got.LastSeen.Before(before) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	got, _ := st.Devices.GetByKey("hb-key")
	t.Fatalf("heartbeat did not update device record: private_ip=%q public_ip=%q", got.PrivateIP, got.PublicIP)
}

// dialWithOrigin opens the WS handshake as a browser would: subprotocol
// credential plus an Origin header.
func dialWithOrigin(tsURL, key, origin string) (*websocket.Conn, *http.Response, error) {
	wsURL := "ws" + strings.TrimPrefix(tsURL, "http") + "/ws"
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"ourway-auth", key},
		HTTPHeader:   http.Header{"Origin": {origin}},
	})
}

// TestHubBrowserOriginHandshake covers the browser handshake itself, which the
// originAllowed unit tests above cannot: websocket.Accept runs its own origin
// check, and its OriginPatterns grammar is filepath.Match, where ".*" is a
// literal dot followed by anything. A single-label origin like "localhost:3100"
// matched nothing, so every browser on localhost was refused with 403 even
// though WS_ORIGINS listed it. originAllowed is the policy; the handshake has
// to agree with it.
func TestHubBrowserOriginHandshake(t *testing.T) {
	ts, st, _ := setupHubTest(t)
	_ = ts // the shared hub's server is not the one under test here
	jwtAuth := auth.NewJWTAuth("test-secret-key")
	hub := NewHub("http://localhost:3000", "localhost:3100")
	router := gin.New()
	router.GET("/ws", func(c *gin.Context) { hub.ServeHTTP(c, st, jwtAuth) })
	allowTS := httptest.NewServer(router)
	t.Cleanup(allowTS.Close)

	dev := addDevice(t, st, "browser-origin", "browser-origin-key")

	conn, resp, err := dialWithOrigin(allowTS.URL, dev.DeviceKey, "http://localhost:3100")
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("browser origin http://localhost:3100 was refused (status %d, %v) although WS_ORIGINS lists it", status, err)
	}
	conn.Close(websocket.StatusNormalClosure, "done")

	if _, resp, err := dialWithOrigin(allowTS.URL, dev.DeviceKey, "https://evil.example.com"); err == nil {
		_ = resp
		t.Fatal("an origin outside WS_ORIGINS was accepted: the allow-list gate is not enforced")
	}
}

// TestHubStoresAgentCapabilities covers the 2.2-1 wire contract: the agent
// reports its own input/capture capability with each metrics sample, the hub
// stores it against the connection's device, and a device whose agent reports
// nothing keeps "unknown" — which the console must render as unknown, never as
// granted.
func TestHubStoresAgentCapabilities(t *testing.T) {
	ts, st, hub := setupHubTest(t)
	go hub.Run()

	reporting := addDevice(t, st, "mac-unit", "mac-unit-key")
	silent := addDevice(t, st, "old-agent", "old-agent-key")

	if got, err := st.Devices.GetByID(reporting.ID); err != nil || got.InputCapability != "unknown" {
		t.Fatalf("a device must start as unknown, got %q (%v)", got.InputCapability, err)
	}

	conn := dialAgent(t, ts.URL, reporting.DeviceKey)
	payload := metricsPayload(reporting.DeviceKey, 33.3)
	payload["input_capability"] = "denied"
	payload["capture_state"] = "ok"
	wsSend(t, conn, "metrics", payload)
	readUntil(t, conn, hopBudget, func(m Message) bool { return m.Type == "metrics" })

	deadline := time.Now().Add(hopBudget)
	var got *models.Device
	var gerr error
	for time.Now().Before(deadline) {
		got, gerr = st.Devices.GetByID(reporting.ID)
		if gerr == nil && got.InputCapability == "denied" && got.CaptureState == "ok" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got == nil || got.InputCapability != "denied" || got.CaptureState != "ok" {
		t.Fatalf("hub did not store the reported capability: device=%+v read-error=%v", got, gerr)
	}

	// An agent that reports nothing must not move the stored value.
	oldConn := dialAgent(t, ts.URL, silent.DeviceKey)
	wsSend(t, oldConn, "metrics", metricsPayload(silent.DeviceKey, 20.0))
	readUntil(t, oldConn, hopBudget, func(m Message) bool { return m.Type == "metrics" })
	time.Sleep(200 * time.Millisecond)
	untouched, err := st.Devices.GetByID(silent.ID)
	if err != nil {
		t.Fatalf("read silent device: %v", err)
	}
	if untouched.InputCapability != "unknown" || untouched.CaptureState != "unknown" {
		t.Errorf("a non-reporting agent changed the record: %q / %q", untouched.InputCapability, untouched.CaptureState)
	}
}

// TestHubCloseSignalsAndWaitsItsLoops pins the shutdown contract every background
// loop of the hub has: `Close` tells it to leave, and — for a loop that promised
// it can leave — waits for it to be gone. It uses a loop of the test's own rather
// than a real one, because the contract is about the handshake between `Close` and
// a loop, and a test can only hold one side of that still while it checks the
// other. See `Hub.Close` for what a process gets out of the waiting part.
func TestHubCloseSignalsAndWaitsItsLoops(t *testing.T) {
	hub := NewHub("", "")

	toldToStop := make(chan struct{})
	hub.watchForShutdown(toldToStop)
	leftHub := make(chan struct{})
	hub.watchForExit(leftHub)

	go func() {
		<-toldToStop
		// A joinable loop closes its exit signal as its last act, after its last
		// use of anything it does not own. That ordering is the whole promise.
		close(leftHub)
	}()

	returned := make(chan struct{})
	go func() {
		hub.Close()
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(hopBudget):
		t.Fatal("Close never returned: it is waiting on a loop it never signalled")
	}
	select {
	case <-toldToStop:
	default:
		t.Error("Close returned without telling the hub's loops to stop")
	}
	select {
	case <-leftHub:
	default:
		t.Error("Close returned while a joinable loop was still running — nothing was waiting for it")
	}

	// `main.go` and every fixture cleanup call this exactly once, but a second
	// call must be a no-op rather than a panic on a closed channel.
	hub.Close()
}

// TestHubCloseStopsTheReaperItStarted is the same contract on the loop that
// actually motivated it, the one `ServeHTTP` starts on the first device
// connection: the stale-device reaper.
//
// What a reaper that outlives its hub was observed doing — in every
// `server/api` test binary that had served one WebSocket connection, and, until
// `main` called `Close`, in the process too — is query the store on its next tick:
// forever, at a store its fixture had already closed, printing `sql: database is
// closed` each time, while flipping the devices of whichever fixture was running
// offline, and reporting their agents gone to whichever webhooks publisher was
// installed. `ws: device … marked offline (stale last_seen)` from an unrelated
// test is the same defect.
//
// The reaper runs on a 30 s ticker, so "it is gone" cannot be shown by waiting for
// the absence of a tick without making the test wait for one. Its exit signal is
// what `Close` waits on, so it is what this asserts: the reaper joined the hub's
// shutdown, and it had left before `Close` returned — which is the property the
// fixture cleanups and `main` rely on when they close the store next.
func TestHubCloseStopsTheReaperItStarted(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory SQLite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	st, err := store.NewWithDB(db)
	if err != nil {
		t.Fatalf("store: %v", err)
	}

	hub := NewHub("", "")
	hub.startReaper(st)

	hub.mu.Lock()
	joined := append([]chan struct{}(nil), hub.waitSignals...)
	hub.mu.Unlock()
	if len(joined) != 1 {
		t.Fatalf("the reaper registered %d joinable loops, want 1: waiting is what keeps a query off a store the process closed", len(joined))
	}

	hub.Close()
	select {
	case <-joined[0]:
	default:
		t.Fatal("Close returned while the reaper had not left — the store it queries can be closed under its next tick")
	}
}
