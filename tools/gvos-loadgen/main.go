// Command gvos-loadgen is the controlled-CPS billing load generator
// (the tool behind the capacity reports — committed so the capacity
// narrative is reproducible). It drives the call/start + call/end
// HTTP face at a fixed call rate, records start-latency percentiles,
// and reports success/failure counts.
//
// Usage:
//
//	go run ./tools/gvos-loadgen -target http://host:8080 -cps 100 -duration 30s
//	  -token <internal-token> -from 1000 -to 8613800138000
//
// Multiple -target values round-robin across gv-core replicas.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type stats struct {
	mu        sync.Mutex
	latencies []float64 // ms
	ok, fail  atomic.Int64
	failCodes map[int]int
	failErrs  int
	stages    map[string]int
}

func (s *stats) init() {
	s.failCodes = map[int]int{}
}

func (s *stats) record(ms float64, ok bool) {
	s.mu.Lock()
	s.latencies = append(s.latencies, ms)
	s.mu.Unlock()
	if ok {
		s.ok.Add(1)
	} else {
		s.fail.Add(1)
	}
}

func (s *stats) report(elapsed time.Duration) {
	s.mu.Lock()
	lat := append([]float64(nil), s.latencies...)
	s.mu.Unlock()
	sort.Float64s(lat)
	if s.failCodes != nil && (len(s.failCodes) > 0 || s.failErrs > 0) {
		fmt.Printf("fail-breakdown: codes=%v transport_errs=%d\n", s.failCodes, s.failErrs)
	}
	if s.stages != nil && len(s.stages) > 0 {
		fmt.Printf("stage-breakdown: %v\n", s.stages)
	}
	pick := func(p float64) float64 {
		if len(lat) == 0 {
			return 0
		}
		i := int(float64(len(lat)-1) * p)
		return lat[i]
	}
	fmt.Printf("elapsed=%s calls=%d ok=%d fail=%d cps=%.1f\n",
		elapsed.Round(time.Millisecond), s.ok.Load()+s.fail.Load(), s.ok.Load(), s.fail.Load(),
		float64(s.ok.Load()+s.fail.Load())/elapsed.Seconds())
	fmt.Printf("start-latency ms: p50=%.1f p95=%.1f p99=%.1f max=%.1f\n",
		pick(0.50), pick(0.95), pick(0.99), lat[len(lat)-1])
}

func main() {
	targets := flag.String("target", "http://127.0.0.1:28080", "comma-separated gv-core base URLs")
	cps := flag.Int("cps", 100, "calls per second")
	duration := flag.Duration("duration", 30*time.Second, "test duration")
	token := flag.String("token", "dev-internal-token", "X-GVOS-Internal token")
	from := flag.String("from", "1000", "from_user")
	to := flag.String("to", "8613800138000", "to_user")
	face := flag.String("face", "signaling", "bench face: signaling|reads|writes|mixed")
	akey := flag.String("akey", "", "admin Bearer key for the admin planes")
	rps := flag.Int("rps", 200, "requests per second for the non-signaling faces")
	flag.Parse()
	if *face != "signaling" && *akey == "" {
		fmt.Println("-akey required for face != signaling")
		os.Exit(2)
	}

	tgt := strings.Split(*targets, ",")
	for i := range tgt {
		tgt[i] = strings.TrimSpace(tgt[i])
	}
	st := &stats{}
	// Connection pool sized for the bench: the default 2 idle conns
	// per host forced a new TCP conn per request under sustained RPS
	// — Windows TIME_WAIT accumulation then failed the tail of the run
	// (measured: 1860 conns → 59% late-run failures at 200 rps).
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
			MaxConnsPerHost:     0,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	if *face != "signaling" {
		fb := &faceBench{target: tgt[0], akey: *akey, st: st, client: client}
		fb.run(*face, *rps, *duration)
		st.report(*duration)
		return
	}

	deadline := time.Now().Add(*duration)
	interval := time.Second / time.Duration(*cps)
	var inFlight sync.WaitGroup
	var sent atomic.Int64

	for time.Now().Before(deadline) {
		start := time.Now()
		// Fire one call (start + end pair) against the next replica.
		t := tgt[int(sent.Load())%len(tgt)]
		sent.Add(1)
		inFlight.Add(1)
		go func(t string) {
			defer inFlight.Done()
			callID := fmt.Sprintf("lg-%d-%d", time.Now().UnixNano(), rand.Intn(100000))
			t0 := time.Now()
			ok := true
			req, _ := http.NewRequest("POST", t+"/v1/call/start",
				strings.NewReader(fmt.Sprintf(`{"call_id":"%s","from_user":"%s","to_user":"%s"}`, callID, *from, *to)))
			req.Header.Set("X-GVOS-Internal", *token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil || resp.StatusCode != 200 {
				ok = false
				if resp != nil {
					resp.Body.Close()
				}
			} else {
				resp.Body.Close()
				req2, _ := http.NewRequest("POST", t+"/v1/call/end",
					strings.NewReader(fmt.Sprintf(`{"call_id":"%s","duration":1,"release":"normal"}`, callID)))
				req2.Header.Set("X-GVOS-Internal", *token)
				req2.Header.Set("Content-Type", "application/json")
				resp2, err2 := client.Do(req2)
				if err2 != nil || resp2.StatusCode != 200 {
					ok = false
				}
				if resp2 != nil {
					resp2.Body.Close()
				}
			}
			st.record(float64(time.Since(t0).Microseconds())/1000.0, ok)
		}(t)
		// Pace to the target rate.
		sleep := interval - time.Since(start)
		if sleep > 0 {
			time.Sleep(sleep)
		}
	}
	inFlight.Wait()
	st.report(*duration)
}

// --- multi-face mode (API bench, 2026-11-29) -------------------------
//
// The original loadgen drives the signaling face only (call/start +
// call/end pairs — the capacity-report tool). The -face flag adds the
// operator-facing planes, which SIPp ladders never touch:
//
//	reads  : GET /v1/admin/accounts, /v1/admin/cdrs (cursor walk),
//	         /v1/admin/risk-rules, /v1/stats — the console's hot paths
//	writes : POST /v1/admin/accounts (create, Idempotency-Key), then
//	         POST /v1/calls (originate 202) + DELETE (cancel) — the
//	         money-adjacent admission paths with their idempotency
//	mixed  : reads at the read-RPS, writes at write-RPS concurrently
//
// The signaling face stays the default so the capacity runbook is
// unchanged. Auth: Bearer admin key (-akey) for the admin planes.
type faceBench struct {
	target string
	akey   string
	st     *stats
	client *http.Client
}

func (f *faceBench) noteFail(code int, err error) {
	f.st.mu.Lock()
	defer f.st.mu.Unlock()
	if err != nil {
		f.st.failErrs++
		return
	}
	if f.st.failCodes == nil {
		f.st.failCodes = map[int]int{}
	}
	f.st.failCodes[code]++
}

func (f *faceBench) doBody(method, path string, body string, idem string) (int, []byte) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, f.target+path, rdr)
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Authorization", "Bearer "+f.akey)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, b
}

func (f *faceBench) do(method, path string, body string, idem string) (int, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, f.target+path, rdr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+f.akey)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// run drives one of the operator faces at the given RPS for the
// duration, pacing per-request like the signaling loop.
func (f *faceBench) run(face string, rps int, duration time.Duration) {
	deadline := time.Now().Add(duration)
	interval := time.Second / time.Duration(rps)
	var wg sync.WaitGroup
	var n atomic.Int64
	readPaths := []string{
		"/v1/admin/accounts?limit=50",
		"/v1/admin/risk-rules",
		"/v1/stats",
		"/v1/admin/cdrs?limit=50",
	}
	for time.Now().Before(deadline) {
		start := time.Now()
		i := int(n.Add(1))
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			t0 := time.Now()
			var ok bool
			switch face {
			case "reads":
				code, err := f.do("GET", readPaths[i%len(readPaths)], "", "")
				ok = err == nil && code == 200
				if !ok {
					f.noteFail(code, err)
				}
			case "writes":
				ok = f.writeOnce(i)
			case "mixed":
				if i%4 == 3 {
					ok = f.writeOnce(i)
				} else {
					code, err := f.do("GET", readPaths[i%len(readPaths)], "", "")
					ok = err == nil && code == 200
				}
			}
			f.st.record(float64(time.Since(t0).Microseconds())/1000.0, ok)
		}(i)
		sleep := interval - time.Since(start)
		if sleep > 0 {
			time.Sleep(sleep)
		}
	}
	wg.Wait()
}

// writeOnce exercises the money-adjacent admission pair: account
// create (Idempotency-Key) then origination 202 + immediate cancel.
func (f *faceBench) writeOnce(i int) bool {
	user := fmt.Sprintf("bench-%d-%d", time.Now().UnixNano()%1e6, i%1000)
	idem := fmt.Sprintf("lg-%d-%d", time.Now().UnixNano(), i)
	code, err := f.do("POST", "/v1/admin/accounts",
		`{"username":"`+user+`","credit":10}`, idem)
	if err != nil || code != 201 {
		f.stageFail("create", code, err)
		return false
	}
	// Unique callee per request: the origination admission carries a
	// 5s same-(caller,callee) anti-storm window (the AI-retry guard) —
	// a fixed pair would 409 DUP_ORIGINATION on every call past the
	// first (found by this bench, stage= calls/409).
	callee := fmt.Sprintf("139%08d", i%100000)
	code, body := f.doBody("POST", "/v1/calls",
		`{"caller":"13800001234","callee":"`+callee+`","account_id":"`+user+`","max_duration_s":600}`,
		idem+"-c")
	if code != 202 {
		f.stageFail("calls", code, nil)
		return false
	}
	// The core mints a UUID call_id; parse it for the cancel.
	var created struct {
		CallID string `json:"call_id"`
	}
	_ = json.Unmarshal(body, &created)
	if created.CallID == "" {
		f.stageFail("parse", 0, nil)
		return false
	}
	code, err = f.do("DELETE", "/v1/calls/"+created.CallID, "", "")
	if err != nil || code != 200 {
		f.stageFail("cancel", code, err)
		return false
	}
	return true
}

func (f *faceBench) stageFail(stage string, code int, err error) {
	f.st.mu.Lock()
	defer f.st.mu.Unlock()
	if f.st.stages == nil {
		f.st.stages = map[string]int{}
	}
	f.st.stages[stage+"/"+itoaB(code)]++
}

func itoaB(n int) string { return fmt.Sprintf("%d", n) }
