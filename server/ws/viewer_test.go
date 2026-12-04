package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"nhooyr.io/websocket"

	"ourway/server/models"
)

// dialRole opens a /ws connection with an explicit role marker.
//
// The dial gets the same hopBudget as every read and write in this package. It
// was one of three hard 5 s deadlines still on this test's path — the other two
// are the shared `dialAgent` and `wsSend` helpers in `hub_test.go`, widened in the
// same pass — and it is the likeliest to trip: the handshake is the hub's most
// contended moment (register the client, evict the older one, broadcast presence),
// so it is the first hop a starved scheduler drops.
func dialRole(t *testing.T, tsURL, cred, role string) (*websocket.Conn, error) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(tsURL, "http") + "/ws"
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"ourway-auth", cred, role},
	})
	if err == nil {
		conn.SetReadLimit(maxFrameBytes)
		t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "test done") })
	}
	return conn, err
}

// readBinary reads until a binary message arrives.
//
// The same budget as every other hop here: a binary frame crossing the hub is
// the same scheduler-exposed round trip as a JSON one, so it does not get a
// tighter deadline.
func readBinary(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for binary message: %v", err)
		}
		if typ == websocket.MessageBinary {
			return data
		}
	}
}

func writeBinary(t *testing.T, conn *websocket.Conn, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hopBudget)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatalf("binary write: %v", err)
	}
}

func TestViewerSessionRelay(t *testing.T) {
	ts, st, hub := setupHubTest(t)
	go hub.Run()
	dev := addDevice(t, st, "target", "target-key")

	remoteTok, remoteHash, _ := models.NewRemoteToken()
	viewerTok, viewerHash, _ := models.NewRemoteToken()
	sess := &models.Session{
		ID: "11111111-1111-1111-1111-111111111111", DeviceID: dev.ID,
		UserID: "33333333-3333-3333-3333-333333333333", Status: "pending",
		RemoteTokenHash: remoteHash, ViewerTokenHash: viewerHash,
	}
	if err := st.Sessions.Create(sess); err != nil {
		t.Fatal(err)
	}

	// Credentials that must not open a viewer connection.
	for name, cred := range map[string]string{"remote token": remoteTok, "device key": dev.DeviceKey, "garbage": "nope"} {
		if _, err := dialRole(t, ts.URL, cred, "viewer"); err == nil {
			t.Errorf("viewer connect with %s must be rejected", name)
		}
	}

	agent := dialAgent(t, ts.URL, dev.DeviceKey)
	remote, err := dialRole(t, ts.URL, remoteTok, "remote")
	if err != nil {
		t.Fatalf("remote dial: %v", err)
	}
	// Wait for the exe's accept to finish before the viewer joins. The test dials
	// the exe first, but "dialed first" only means "requested first": the hub's
	// accept for each role runs on its own goroutine and resolves the connection's
	// identity from the database before it is done, so letting both in at once made
	// which of the two connections the other could see a matter of scheduling.
	// Nothing here is about the order of connects — that symmetry is
	// `TestAdmitDeliversViewerAttachWhateverConnectsFirst` — so the handshake is
	// sequenced out, and `binary_frames` is the exe's own signal that it is over.
	readUntil(t, remote, hopBudget, func(m Message) bool { return m.Type == "binary_frames" })
	viewer, err := dialRole(t, ts.URL, viewerTok, "viewer")
	if err != nil {
		t.Fatalf("viewer dial: %v", err)
	}

	// The exe is told to switch to the framed protocol.
	readUntil(t, remote, hopBudget, func(m Message) bool { return m.Type == "viewer_attach" })

	// Framed frames pass through verbatim; legacy JPEGs are wrapped.
	rich := []byte{frameKindTiles, 0, 0, 10, 0, 10, 0, 0}
	writeBinary(t, remote, rich)
	if got := readBinary(t, viewer); !bytes.Equal(got, rich) {
		t.Errorf("framed frame altered: %x", got)
	}
	jpeg := []byte{0xFF, 0xD8, 1, 2, 3}
	writeBinary(t, remote, jpeg)
	if got := readBinary(t, viewer); !bytes.Equal(got, append([]byte{frameKindFull, 0}, jpeg...)) {
		t.Errorf("legacy frame not wrapped: %x", got)
	}

	// Viewer -> exe: allowed types only, order preserved.
	wsSend(t, viewer, "command", map[string]string{"cmd": "format c:"})
	wsSend(t, viewer, "clipboard", map[string]string{"text": "hello"})
	// `viewer_attach` and `binary_frames` are the hub's own connect-time
	// announcements for this session, never a relay of something the viewer sent,
	// so they are not what "disallowed types are not relayed" is about. Skipping
	// them and only them keeps the assertion about what the viewer's messages turn
	// into.
	m := readUntil(t, remote, hopBudget, func(m Message) bool {
		return m.Type != "ping" && m.Type != "viewer_attach" && m.Type != "binary_frames"
	})
	if m.Type != "clipboard" {
		t.Errorf("exe got %q first; disallowed type must not be relayed", m.Type)
	}

	// Ctrl+Alt+Del goes to the agent service, not the exe.
	wsSend(t, viewer, "special_key", map[string]string{"key": "ctrl_alt_del"})
	got := readUntil(t, agent, hopBudget, func(m Message) bool { return m.Type == "send_sas" })
	if got == nil {
		t.Fatal("agent did not receive send_sas")
	}
	// Other special keys are refused.
	wsSend(t, viewer, "special_key", map[string]string{"key": "win_l"})

	// Exe -> viewer: allowed types only.
	wsSend(t, remote, "command", nil)
	wsSend(t, remote, "monitor_list", []map[string]int{{"id": 0, "w": 1920, "h": 1080}})
	ml := readUntil(t, viewer, hopBudget, func(m Message) bool { return m.Type == "monitor_list" })
	if ml == nil {
		t.Fatal("viewer did not receive monitor_list")
	}

	// The API's session_end reaches the viewer.
	hub.SendToViewer(sess.ID, "session_end", nil)
	readUntil(t, viewer, hopBudget, func(m Message) bool { return m.Type == "session_end" })

	// Closing the viewer ends the session and stops the device.
	viewer.Close(websocket.StatusNormalClosure, "bye")
	readUntil(t, agent, hopBudget, func(m Message) bool { return m.Type == "session_end" })
	if got, err := st.Sessions.GetByID(sess.ID); err != nil || got.Status != "ended" {
		t.Errorf("session status after viewer left = %v (err %v), want ended", got, err)
	}
}

// TestAdmitDeliversViewerAttachWhateverConnectsFirst is the deterministic,
// unit-level form of the relay above, and the guard for the failure that made
// this package the suite's one long-standing intermittent test.
//
// The CI failure it pins (PR #109, run 47239172541) read
//
//	viewer_test.go:100: no matching message after 1m0s, having received 3
//	message(s): binary_frames viewer_detach session_end . Still connected when
//	the budget ran out
//
// and the hub's own log four lines earlier said why, in that order:
//
//	ws: viewer_attach for session 11111111-… not delivered on exe connect:
//	    viewer is attached but the exe is not registered for device target-key
//	ws: client remote:target-key registered (remote)
//
// The hub refused to tell an exe about its own session's viewer because it could
// not find that exe in the client map — **the exe whose connection it was in the
// middle of accepting** — and introduced it one line later.
// `TestViewerSessionRelay` then sat in `readUntil` for the whole of `hopBudget`.
// The diagnostics in `readUntil` were written to describe exactly that stall,
// and the message list they print is what finally identified it: three messages
// and a socket still open is not a peer that hung up, it is a message the hub
// never queued.
//
// Both orders are asserted because the design depends on their symmetry: the
// viewer side looks the exe up, the exe side looks the viewer up, and so
// whichever of the two connections lands last is the one that can complete the
// pairing. Break that and a session is stuck on legacy JPEG frames for its whole
// life — in production not a failed test but a remote session an operator cannot
// use, with one log line as its only trace.
func TestAdmitDeliversViewerAttachWhateverConnectsFirst(t *testing.T) {
	// Deliberately no `go h.Run()`. The property is that a connection is usable
	// the moment the handshake completes, not the moment the hub loop gets
	// around to it: the hand-off was a send on a buffered channel (100 slots,
	// 1000 for a distributed hub), so it never waits, and on a box busy
	// elsewhere the loop can be a whole sweep behind the handshake. A test that
	// started the loop could not tell those two moments apart — which is how
	// this survived review: the race is not in the relay, it is in what the
	// relay does before the hub has been told the relay exists.
	h := NewHub("", "")

	sess := &models.Session{ID: "sess-1", DeviceID: "target-id", Status: "active"}
	newExe := func() *Client {
		return &Client{ID: "remote:target-key", Type: "remote", DeviceKey: "target-key", SendCh: make(chan []byte, 8)}
	}
	newViewer := func() *Client {
		return &Client{ID: "viewer:sess-1", Type: "viewer", DeviceKey: "target-key", SendCh: make(chan []byte, 8), BinCh: make(chan []byte, 4)}
	}

	// Exe last. A viewer is already attached to this session, so this is the
	// case the CI log shows failing.
	h.mu.Lock()
	h.clients["viewer:sess-1"] = newViewer()
	h.mu.Unlock()

	exe := newExe()
	h.admit(exe, sess, nil)
	if m := readQueued(t, exe); m.Type != "viewer_attach" {
		t.Fatalf("an exe joining a session that already has a viewer was told %q, want viewer_attach", m.Type)
	}
	// Every hop after this one — frames, keyframe requests, viewer_detach,
	// clipboard — addresses the exe by identity instead of holding this
	// pointer, so being in the map is part of what "connected" means.
	if !h.sendRemoteExe("target-key", []byte("probe")) {
		t.Fatal("the admitted exe is not addressable by device key, so every later message the viewer sends is dropped")
	}

	// Exe first, viewer last: the same pairing must complete from the other
	// side, which is the case that has always worked.
	h2 := NewHub("", "")
	exeFirst := newExe()
	h2.admit(exeFirst, sess, nil)
	if m := readQueued(t, exeFirst); m.Type != "binary_frames" {
		t.Fatalf("an exe with no viewer attached was told %q, want only binary_frames", m.Type)
	}
	if n := len(exeFirst.SendCh); n != 0 {
		t.Fatalf("an exe with no viewer attached also received %d further message(s), want none", n)
	}
	h2.admit(newViewer(), nil, sess)
	if m := readQueued(t, exeFirst); m.Type != "viewer_attach" {
		t.Fatalf("an already-connected exe was told %q when its viewer attached, want viewer_attach", m.Type)
	}
}

// readQueued returns the next message the hub queued for a client, and says
// plainly if the hub queued nothing at all — which from outside looks exactly
// like a peer that never sent anything.
func readQueued(t *testing.T, c *Client) Message {
	t.Helper()
	select {
	case raw := <-c.SendCh:
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("the hub queued a message this package cannot parse: %v (%s)", err, raw)
		}
		return m
	default:
		t.Fatalf("nothing was ever queued for %s", c.ID)
		return Message{}
	}
}

// A slow viewer loses the oldest frames; since later frames may be
// diffs against a dropped one, the exe must be asked for a keyframe.
func TestViewerDropRequestsKeyframe(t *testing.T) {
	h := NewHub("", "")
	remote := &Client{ID: "remote:k", Type: "remote", SendCh: make(chan []byte, 8)}
	viewer := &Client{ID: "viewer:s1", Type: "viewer", DeviceKey: "k", SendCh: make(chan []byte, 8), BinCh: make(chan []byte, 4)}
	h.clients[remote.ID], h.clients[viewer.ID] = remote, viewer

	for i := 0; i < 6; i++ {
		h.sendViewerFrame("s1", []byte{frameKindFull, 0, byte(i)})
	}
	select {
	case m := <-remote.SendCh:
		if !strings.Contains(string(m), "request_keyframe") {
			t.Errorf("unexpected message to exe: %s", m)
		}
	default:
		t.Fatal("no keyframe request after dropping frames")
	}
	// Newest frames are kept.
	var last byte
	for len(viewer.BinCh) > 0 {
		last = (<-viewer.BinCh)[2]
	}
	if last != 5 {
		t.Errorf("newest frame not kept, last=%d", last)
	}
	// Rate limited: more drops within a second send no second request.
	for i := 0; i < 6; i++ {
		h.sendViewerFrame("s1", []byte{frameKindFull, 0, 9})
	}
	if len(remote.SendCh) != 0 {
		t.Error("keyframe request not rate limited")
	}
}
