// Dispatcher backlog and retry-schedule behaviour.
//
// The original defects:
//   - the fan-out loop spawned one goroutine per (event × subscription)
//     and each failing delivery SLEPT through the whole retry schedule
//     (~8.6h on defaults): a dead endpoint plus a busy call plane grew
//     the goroutine count without bound;
//   - concurrent per-event goroutines could deliver seq 5 before seq 4;
//   - NextRetry read the admin-tunable Backoff slice without the lock
//     SetBackoff writes it with — a len/index pair straddling a
//     schedule swap could index out of range (and is a -race failure).
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
)

// hangTransport blocks every request until the test releases it, then
// answers 200 — the shape of an endpoint that accepts connections and
// never replies.
type hangTransport struct {
	release chan struct{}
	mu      sync.Mutex
	n       int
}

func (h *hangTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-h.release
	h.mu.Lock()
	h.n++
	h.mu.Unlock()
	return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
}

// orderTransport records the seq of every envelope it receives.
type orderTransport struct {
	mu   sync.Mutex
	seqs []int64
}

func (o *orderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var env struct {
		Seq int64 `json:"seq"`
	}
	raw, _ := io.ReadAll(req.Body)
	_ = json.Unmarshal(raw, &env)
	o.mu.Lock()
	o.seqs = append(o.seqs, env.Seq)
	o.mu.Unlock()
	return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
}

func TestBacklogIsBoundedPerSubscription(t *testing.T) {
	ht := &hangTransport{release: make(chan struct{})}
	defer close(ht.release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dsp := NewDispatcher(ctx, &Deliverer{Client: &http.Client{Transport: ht, Timeout: 30 * time.Second}})
	dsp.SetSubscriptions([]Subscription{
		{ID: "slow", URL: "https://slow.example/hook", Secret: "s", Active: true, Events: []string{"gvos.ops.note"}},
	})

	base := runtime.NumGoroutine()
	const events = 1000
	start := time.Now()
	for i := 0; i < events; i++ {
		dsp.Publish("gvos.ops.note", map[string]int{"i": i})
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("publishing %d events blocked for %s (the fan-out must never wait on delivery)", events, d)
	}
	time.Sleep(300 * time.Millisecond) // let the loop fan everything out

	grew := runtime.NumGoroutine() - base
	if grew > 25 {
		t.Errorf("goroutines grew by %d for %d events against one hanging endpoint: delivery is unbounded (one sleeping goroutine per event)", grew, events)
	}
}

func TestDeliveryOrderMatchesSeq(t *testing.T) {
	ot := &orderTransport{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dsp := NewDispatcher(ctx, &Deliverer{Client: &http.Client{Transport: ot}})
	dsp.SetSubscriptions([]Subscription{
		{ID: "ord", URL: "https://ord.example/hook", Secret: "s", Active: true, Events: []string{"gvos.cdr.completed"}},
	})

	const events = 60
	for i := 0; i < events; i++ {
		dsp.PublishEnvelope("cdr.completed", "demo", map[string]int{"i": i})
	}
	if !waitUntil(func() bool {
		ot.mu.Lock()
		defer ot.mu.Unlock()
		return len(ot.seqs) == events
	}) {
		ot.mu.Lock()
		n := len(ot.seqs)
		ot.mu.Unlock()
		t.Fatalf("only %d of %d events delivered", n, events)
	}
	ot.mu.Lock()
	defer ot.mu.Unlock()
	for i, seq := range ot.seqs {
		if seq != int64(i+1) {
			t.Fatalf("delivery order != seq order at position %d: got %v", i, ot.seqs)
		}
	}
}

func TestBackoffSwapWhileRetriesReadIt(t *testing.T) {
	// Restore the default schedule for sibling tests.
	defer func() {
		_ = SetBackoff([]time.Duration{
			1 * time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour,
		})
	}()
	short := []time.Duration{time.Second, 2 * time.Second}
	long := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // the admin plane tuning the schedule (PUT retry-policy)
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				_ = SetBackoff(short)
			} else {
				_ = SetBackoff(long)
			}
		}
	}()
	// Readers: every retry decision on every delivery goroutine.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		for attempt := 1; attempt <= 10; attempt++ {
			d, more := NextRetry(attempt)
			if more && d <= 0 {
				t.Fatalf("NextRetry(%d) = %v with more=true", attempt, d)
			}
			if n := ScheduleLen(); n < 1 || n > 10 {
				t.Fatalf("ScheduleLen() = %d", n)
			}
			_ = fmt.Sprint(CurrentBackoffMinutes())
		}
	}
	close(stop)
	wg.Wait()
}
