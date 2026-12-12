// The per-connection media pump must die with its connection.
//
// runMediaLoop created a `done` channel for the pump goroutine and
// never closed it on ANY return path: when the client disconnected
// (or sent a close frame, or the read deadline expired), the reader
// loop returned while the pump stayed blocked forever in
// select{<-done, <-out} — one leaked goroutine per media connection,
// each pinning two stream subscriptions that keep receiving (and
// dropping) every chunk of the still-live call.
package api

import (
	"bufio"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/mediamain/mediastream"
)

func waitForMedia(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition never met: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMediaPumpGoroutineDiesWithConnection(t *testing.T) {
	s := NewServer()
	stream := s.media.Open("leak-1")

	client, server := net.Pipe()
	loopDone := make(chan struct{})
	go func() {
		s.runMediaLoop(server, bufio.NewReader(server), "leak-1")
		close(loopDone)
	}()

	// The pump subscribed on both directions (ready gate passed).
	waitForMedia(t, "pump subscribed", func() bool {
		return stream.Subscribers(mediastream.Uplink) == 1 && stream.Subscribers(mediastream.Downlink) == 1
	})
	withPump := runtime.NumGoroutine()

	// Client walks away: the reader loop must return and take the pump
	// with it — including its subscriptions.
	client.Close()
	select {
	case <-loopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("runMediaLoop did not return after the client disconnected")
	}
	waitForMedia(t, "pump released its subscriptions", func() bool {
		return stream.Subscribers(mediastream.Uplink) == 0 && stream.Subscribers(mediastream.Downlink) == 0
	})
	// And the goroutine is actually gone (give the scheduler a beat).
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() >= withPump && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n >= withPump {
		t.Errorf("goroutines still %d after the media connection ended (was %d with the pump running): the pump goroutine leaked", n, withPump)
	}
}

// Many connect/disconnect cycles must not accumulate goroutines — the
// shape of a long-lived replica serving AI media clients.
func TestMediaConnectionsDoNotAccumulate(t *testing.T) {
	s := NewServer()
	s.media.Open("leak-2")
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	base := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		client, server := net.Pipe()
		loopDone := make(chan struct{})
		go func() {
			s.runMediaLoop(server, bufio.NewReader(server), "leak-2")
			close(loopDone)
		}()
		// Let the pump subscribe, then disconnect.
		deadline := time.Now().Add(time.Second)
		for s.media.Get("leak-2").Subscribers(mediastream.Uplink) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		client.Close()
		select {
		case <-loopDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("connection %d: runMediaLoop did not return", i)
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > base+3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base+3 {
		t.Errorf("20 media connections left goroutines at %d (baseline %d): pumps are not dying with their connections", n, base)
	}
	// Every pump releases its subscriptions on the way out (the
	// goroutine bound above still tolerates a few mid-exit pumps).
	waitForMedia(t, "all subscriptions released", func() bool {
		return s.media.Get("leak-2").Subscribers(mediastream.Uplink) == 0 &&
			s.media.Get("leak-2").Subscribers(mediastream.Downlink) == 0
	})
}
