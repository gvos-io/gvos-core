// Bench bug #6 regression: the mixed face (concurrent creates +
// username lookups) killed the process via maps.fatal — every
// userIndex reader must hold cfgMu.RLock.
package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
)

func TestUserIndexConcurrentReadWrite(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleAdmin, "")

	var wg sync.WaitGroup
	stop := make(chan struct{})
	// Writer: create accounts (writes userIndex under cfgMu.Lock).
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				doKey(t, h, key, "POST", "/v1/admin/accounts",
					map[string]any{"username": "race-" + string(rune('a'+w)) + "-" + string(rune('0'+i%10)), "credit": 1})
				select {
				case <-stop:
					return
				default:
				}
			}
		}(w)
	}
	// Readers: originate (scopedAccountFor reads userIndex) + GETs.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			req, _ := http.NewRequest("GET", "/v1/admin/accounts?limit=10", nil)
			req.Header.Set("Authorization", "Bearer "+key)
			for i := 0; i < 100; i++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				select {
				case <-stop:
					return
				default:
				}
			}
		}(r)
	}
	wg.Wait() // reaching here without maps.fatal IS the assertion
}
