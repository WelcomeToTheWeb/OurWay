package events

import (
	"context"
	"sync/atomic"

	"ourway/server/webhooks"
)

// publisher is the installation's event sink, or nil when the installation has
// none. It is atomic rather than a plain pointer because the two sides of the
// handoff do not otherwise share a happens-before edge: the write comes from
// `api.SetupRouter`, and the reads come from goroutines that write has no way
// to see — the stale-device reaper in `server/ws` is one, and anything holding
// a hub is another. A plain pointer there is a data race by the memory model,
// and `go test -race ./...` proved it: `TestSAMLReplayedAssertionIsRefused`
// failed because the reaper of a fixture that had already finished read the
// global while the next fixture's `SetupRouter` was storing a new dispatcher
// into it (`events.go:18` read against `events.go:13` write).
//
// A pointer load rather than a mutex because `Publish` sits on the WebSocket
// hot path — `session_frame`, `device_online`, `device_offline` — where a lock
// would be paid for by every frame and buys nothing a single-word load does
// not already give.
var publisher atomic.Pointer[webhooks.Dispatcher]

// SetPublisher sets the global event publisher. Passing nil means "no sink",
// which `Publish` treats as nothing to do.
//
// Production calls it exactly once, at startup. That is what made the race
// above so cheap to miss for so long: it is not reachable in the running
// product, only in a process that builds more than one router — which is what
// a Go package's test binary does.
func SetPublisher(d *webhooks.Dispatcher) {
	publisher.Store(d)
}

// Publish sends an event to all subscribed webhooks.
func Publish(eventType string, data interface{}) {
	// One load, then work against that dispatcher for the whole event: a
	// concurrent SetPublisher must not be able to hand a single event to two
	// sinks half-way through.
	d := publisher.Load()
	if d == nil {
		return
	}
	d.Publish(context.Background(), webhooks.Event{
		Type: eventType,
		Data: data,
	})
}
