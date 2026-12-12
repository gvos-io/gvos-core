// sources.go: dynamic multi-source blocklist feeds (the VOS "dynamic
// multi-source blacklist" module's open equivalent). GVOS_BLOCKLIST_SOURCES
// lists feeds as "tag@url,tag2@url2"; each feed returns one prefix per
// line ("8613" or "8613 deny"), re-fetched on an interval and applied
// as a TTL'd Reload — a stale/dead feed simply stops contributing.
package blocklist

import (
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Feed is one external prefix source.
type Feed struct {
	Tag string
	URL string
}

// ParseFeedSpec parses "tag@url" pairs from the env list.
func ParseFeedSpec(spec string) []Feed {
	var out []Feed
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		tag, url, found := strings.Cut(part, "@")
		if !found || tag == "" || url == "" {
			log.Printf("blocklist feed spec %q malformed (want tag@url), skipped", part)
			continue
		}
		out = append(out, Feed{Tag: tag, URL: url})
	}
	return out
}

// feedFetchTimeout bounds ONE feed fetch. A server that accepts the
// connection and never answers used to park the single refresh loop
// for good (the default client has no timeout) and starve every other
// feed. A var so tests can shorten it.
var feedFetchTimeout = 15 * time.Second

// feedClient is shared so consecutive fetches reuse connections; the
// per-request context deadline is the effective bound.
var feedClient = &http.Client{Timeout: time.Minute}

// fetchFeed pulls one feed's prefix lines (HTTP GET; a feed that
// serves anything else just yields nothing — fail-open by design:
// a dead fraud feed must never take the platform down).
func fetchFeed(ctx context.Context, f Feed, ttl time.Duration) []Entry {
	ctx, cancel := context.WithTimeout(ctx, feedFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", f.URL, nil)
	if err != nil {
		return nil
	}
	resp, err := feedClient.Do(req)
	if err != nil {
		log.Printf("blocklist feed %s: %v (skipped this round)", f.Tag, err)
		return nil
	}
	// Drain (bounded) so the keep-alive connection is reused.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != 200 {
		log.Printf("blocklist feed %s: status %d (skipped)", f.Tag, resp.StatusCode)
		return nil
	}
	expiry := time.Now().Add(ttl)
	var out []Entry
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kind, scope := "black", "dest"
		fields := strings.Fields(line)
		prefix := fields[0]
		for _, extra := range fields[1:] {
			if extra == "white" || extra == "black" {
				kind = extra
			}
			if extra == "src" {
				scope = "src"
			}
		}
		out = append(out, Entry{
			Kind: kind, Scope: scope, Pattern: prefix,
			Source: f.Tag, ExpiresAt: expiry,
		})
	}
	return out
}

// RefreshAll fetches every feed and swaps the fresh dynamic entries in
// for the previous ones. The API-owned (permanent) set is untouched:
// ReloadDynamic keeps it under the list lock. The loop used to hand
// Reload one Snapshot() captured at start — a rule added through the
// API stopped being enforced at the next refresh and a removed one
// came back.
func RefreshAll(ctx context.Context, l *List, feeds []Feed, ttl time.Duration) (dynamic int) {
	// Feeds are fetched concurrently: one pass costs at most one
	// feedFetchTimeout, not one per (possibly stalling) feed.
	fetched := make([][]Entry, len(feeds))
	var wg sync.WaitGroup
	for i, f := range feeds {
		wg.Add(1)
		go func(i int, f Feed) {
			defer wg.Done()
			fetched[i] = fetchFeed(ctx, f, ttl)
		}(i, f)
	}
	wg.Wait()
	var fresh []Entry
	for _, entries := range fetched {
		fresh = append(fresh, entries...)
	}
	l.ReloadDynamic(fresh)
	return len(fresh)
}

// RunFeedLoop re-fetches on a ticker until the parent ctx ends or the
// returned stop runs (the api layer starts it when a feed spec is set).
// stop cancels the loop's own context and waits for it to exit — it
// returns even when the parent context is never cancelled, and it is
// safe to call more than once.
func RunFeedLoop(ctx context.Context, l *List, feeds []Feed, interval, ttl time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	t := time.NewTicker(interval)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				n := RefreshAll(ctx, l, feeds, ttl)
				if n > 0 {
					log.Printf("blocklist feeds refreshed: %d dynamic entries", n)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			t.Stop()
			<-done
		})
	}
}

// SourceStats counts entries per source (observability).
func SourceStats(l *List) map[string]int {
	out := map[string]int{}
	for _, e := range l.Snapshot() {
		tag := e.Source
		if tag == "" {
			tag = "static"
		}
		out[tag]++
	}
	return out
}
