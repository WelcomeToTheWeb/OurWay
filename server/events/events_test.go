package events

import (
	"sync"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"ourway/server/store"
	"ourway/server/webhooks"
)

// dispatcherSink builds a live dispatcher over its own in-memory store, so the
// publisher handoff can be exercised against a real sink: a nil dispatcher
// would settle nothing, because the call site that races is the one that
// *uses* the pointer it loaded.
func dispatcherSink(t *testing.T) *webhooks.Dispatcher {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory SQLite: %v", err)
	}
	st, err := store.NewWithDB(db)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	return webhooks.NewDispatcher(st)
}

// TestPublishAndSetPublisherDoNotRace is a `-race` test: it asserts nothing an
// optimised build could observe, and its purpose is to fail loudly under
// `go -C server test -race ./...` if the publisher handoff ever stops being
// synchronised.
//
// It reproduces the shape that reddened CI on 2026-12-04. Every fixture in
// `server/api` builds a router, and a router installs the package's publisher
// (`api.SetupRouter` → `SetPublisher`). One of those fixtures also served a
// WebSocket connection, which starts the hub's stale-device reaper — a
// goroutine that outlives the test that started it and calls `Publish` on every
// tick, forever. So the store from fixture N+1 landed while fixture N's reaper
// was mid-read of the word it had just loaded: two DATA RACE reports — one on
// the pointer itself, one on the fields of the dispatcher it pointed at — and a
// failure blamed on whichever SAML test happened to be running.
//
// Two sinks, swapped between, because the reports named both halves: the load
// that races `SetPublisher`, and the work done with what was loaded. One
// iteration of that is what `events.go` promises never to happen — `Publish`
// loads once and spends the whole event on the dispatcher it got.
func TestPublishAndSetPublisherDoNotRace(t *testing.T) {
	a, b := dispatcherSink(t), dispatcherSink(t)
	t.Cleanup(func() { SetPublisher(nil) })

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// A reader like the reaper: read the publisher, act on it, repeat.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			Publish("device_offline", map[string]string{"device_id": "unit-1"})
		}
	}()
	// A second reader, because the window the detector needs is one reader
	// between loading and using while the swap lands.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			Publish("alert_created", map[string]string{"id": "alert-1"})
		}
	}()

	for i := 0; i < 20000; i++ {
		if i%2 == 0 {
			SetPublisher(a)
		} else {
			SetPublisher(b)
		}
	}
	close(stop)
	wg.Wait()

	// The part worth pinning even without the detector: a process with no sink
	// is not an error, it is a process with nothing to notify. Every `Publish`
	// call site on the WebSocket path assumes this.
	SetPublisher(nil)
	Publish("alert_created", map[string]string{"id": "alert-1"})
}
