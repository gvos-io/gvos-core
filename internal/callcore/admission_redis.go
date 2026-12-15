// admission_redis.go: the cross-replica admission ledger (redis
// adoption Phase 2). Concurrent = per-account ZSET (member=callID,
// score=start unix); the whole-chain check pipelines ZCARD over the
// chain keys. CPS = per-second counter with a 1s TTL. The local calls
// map stays the runtime-detail owner (interim driver, teardown); this
// ledger is the shared truth replicas admit against.
package callcore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/gvos-io/gvos-core/internal/shared/rds"
)

const (
	// ZombiTTL bounds how long a crashed replica's calls linger in the
	// ledger before any replica's sweeper settles them.
	ZombieTTL = 15 * time.Minute
	// ZombieTTLSeconds is the Lua-side spelling of ZombiTTL (the script
	// body is concatenated, not parameterised — EXPIRE takes the number
	// verbatim).
	ZombieTTLSeconds = int(ZombieTTL / time.Second)
)

// AdmissionR is the Redis admission face.
type AdmissionR struct {
	rdb *rds.Client
}

// NewAdmissionR wires the ledger.
func NewAdmissionR(c *rds.Client) *AdmissionR { return &AdmissionR{rdb: c} }

func callsKey(id string) string { return rds.Prefix + "calls:" + id }

func cpsKey(id string, sec int64) string {
	return fmt.Sprintf("%scps:%s:%d", rds.Prefix, id, sec)
}

// EndChain removes the call from every chain key it was mirrored onto
// (teardown and the post-admit rollback path).
func (a *AdmissionR) EndChain(ctx context.Context, callID string, chain []string) error {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	pipe := a.rdb.Raw().Pipeline()
	for _, id := range chain {
		pipe.ZRem(ctx, callsKey(id), callID)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ErrAdmissionUnavailable: the admission ledger (Redis) could not be
// consulted. Admission still refuses the call (money-adjacent,
// fail-closed), but the caller answers 503 instead of a limit rejection.
var ErrAdmissionUnavailable = errors.New("admission authority unavailable")

// The atomic single-round-trip admission+registration.
// One Lua script over the whole chain key set: the concurrent check
// (ZCARD+1 <= cap on every capped key), the CPS INCR check, then the
// ZADD registration onto every chain key — the check and the write
// execute back-to-back inside Redis, closing the TOCTOU oversell that
// a non-atomic check-then-register pair would leave between replicas.
//
// KEYS   = chain calls keys, in chain order (own first)
// ARGV   = [callID, startUnix, unused pad, unused pad,
//
//	per-KEYS concurrency cap (0 = uncapped),
//	then per-KEYS the CPS counter key ('' = uncapped),
//	then per-KEYS the CPS cap]
//
// Return = 0 admitted; KEYS index i (>0) when KEYS[i] is over its
//
//	concurrency cap; -i when chain member i is over its CPS cap.
var admitScript = rds.NewScript(`
local cid = ARGV[1]
local score = tonumber(ARGV[2])
local n = #KEYS
-- Drop members whose heartbeat (score) is older than the zombie TTL.
-- Score is last-seen unix time, refreshed by Touch; a start-time
-- score used to evict calls that were still up past 15 minutes.
local cutoff = score - ` + fmt.Sprint(ZombieTTLSeconds) + `
for i = 1, n do
  redis.call('ZREMRANGEBYSCORE', KEYS[i], '-inf', cutoff)
end
for i = 1, n do
  local cap = tonumber(ARGV[5 + i])
  if cap > 0 then
    local live = redis.call('ZCARD', KEYS[i])
    if live + 1 > cap then
      return i
    end
  end
end
-- CPS: every capped member of the chain counts this start against its
-- own window (an ancestor's cap bounds its whole sub-tree). On a
-- reject the windows already bumped are rolled back so the refused
-- start leaves no ghost slot behind.
local bumped = {}
for i = 1, n do
  local k = ARGV[5 + n + i]
  if k ~= '' then
    local c = redis.call('INCR', k)
    if c == 1 then redis.call('EXPIRE', k, 1) end
    bumped[#bumped + 1] = k
    if c > tonumber(ARGV[5 + 2 * n + i]) then
      for j = 1, #bumped do
        if redis.call('DECR', bumped[j]) < 0 then redis.call('DEL', bumped[j]) end
      end
      return -i
    end
  end
end
for i = 1, n do
  redis.call('ZADD', KEYS[i], score, cid)
  redis.call('EXPIRE', KEYS[i], ` + fmt.Sprint(ZombieTTLSeconds) + `)
end
return 0
`)

// AdmitCallChain runs admitScript. chain = account IDs (own first, then
// ancestors); caps maps account ID -> concurrent cap and cpsCaps
// account ID -> calls-per-second cap (0/absent = uncapped). Errors:
// *ErrLimit names the chain member that rejected (concurrency or CPS);
// Redis failure is admission failure — the merged path is
// money-adjacent, so "could not check" must refuse the call.
func (a *AdmissionR) AdmitCallChain(ctx context.Context, chain []string, caps, cpsCaps map[string]int, callID string, start time.Time) error {
	if len(chain) == 0 {
		return errors.New("admit: empty chain")
	}
	sec := start.Unix()
	keys := make([]string, 0, len(chain))
	args := make([]any, 0, 3*len(chain)+5)
	// ARGV[3] and ARGV[4] are unused pads (the KEYS/ARGV contract
	// above keeps the per-KEYS blocks aligned at ARGV[6]).
	args = append(args, callID, sec, 0, "", 0)
	for _, id := range chain {
		keys = append(keys, callsKey(id))
		args = append(args, caps[id])
	}
	for _, id := range chain {
		if cpsCaps[id] > 0 {
			args = append(args, cpsKey(id, sec))
		} else {
			args = append(args, "")
		}
	}
	for _, id := range chain {
		args = append(args, cpsCaps[id])
	}
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	res, err := admitScript.Run(ctx, a.rdb, keys, args...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAdmissionUnavailable, err)
	}
	v, _ := res.(int64)
	switch {
	case v == 0:
		return nil
	case v < 0:
		i := int(-v) - 1 // KEYS index -> chain index
		if i < 0 || i >= len(chain) {
			return fmt.Errorf("admit: bad script result %d", v)
		}
		detail := "starts this second (ledger) over cap"
		if i > 0 {
			detail = "sub-tree " + detail
		}
		return &ErrLimit{AccountID: chain[i], Kind: "cps", Detail: detail}
	default:
		i := int(v) - 1 // KEYS index -> chain index
		if i < 0 || i >= len(chain) {
			return fmt.Errorf("admit: bad script result %d", v)
		}
		if i == 0 {
			return &ErrLimit{AccountID: chain[i], Kind: "concurrent",
				Detail: "live (ledger) over cap"}
		}
		return &ErrLimit{AccountID: chain[i], Kind: "concurrent",
			Detail: "sub-tree live (ledger) over cap"}
	}
}

// ReleaseCPS rolls the CPS windows back after a successful AdmitCall
// whose subsequent reserve failed — without this the slots are ghost
// occupancy until the 1s TTL expires. Only the chain's capped members
// have a window.
func (a *AdmissionR) ReleaseCPS(ctx context.Context, chain []string, cpsCaps map[string]int, start time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	pipe := a.rdb.Raw().Pipeline()
	var bumped []string
	for _, id := range chain {
		if cpsCaps[id] > 0 {
			k := cpsKey(id, start.Unix())
			bumped = append(bumped, k)
			pipe.Decr(ctx, k)
		}
	}
	if len(bumped) == 0 {
		return nil
	}
	res, err := pipe.Exec(ctx)
	if err != nil {
		return err
	}
	for i, cmd := range res {
		if n, err := cmd.(*redis.IntCmd).Result(); err == nil && n < 0 {
			_ = a.rdb.Raw().Del(ctx, bumped[i]).Err()
		}
	}
	return nil
}

// Touch refreshes the heartbeat score of a live call on every chain
// key and renews the key TTL. XX means a missing member is not
// reinserted: End already removed it. The score is last-seen, not
// start time — a start-time score made the admit script delete every
// call older than ZombieTTL while it was still up.
func (a *AdmissionR) Touch(ctx context.Context, callID string, chain []string, at time.Time) error {
	if len(chain) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	pipe := a.rdb.Raw().Pipeline()
	score := float64(at.Unix())
	for _, id := range chain {
		k := callsKey(id)
		pipe.ZAddArgs(ctx, k, redis.ZAddArgs{
			XX:      true,
			Members: []redis.Z{{Score: score, Member: callID}},
		})
		pipe.Expire(ctx, k, ZombieTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// Zombies lists ledger members whose heartbeat is older than the TTL
// (the sweeper's cross-replica settle source). Score is last Touch,
// falling back to start time until the first heartbeat.
func (a *AdmissionR) Zombies(ctx context.Context, accountID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	cutoff := fmt.Sprintf("%d", time.Now().Add(-ZombieTTL).Unix())
	return a.rdb.Raw().ZRangeByScore(ctx, callsKey(accountID), &redis.ZRangeBy{
		Max: cutoff, Min: "-inf", Count: 100,
	}).Result()
}

// Remove drops a settled zombie from the ledger.
func (a *AdmissionR) Remove(ctx context.Context, accountID, callID string) error {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	return a.rdb.Raw().ZRem(ctx, callsKey(accountID), callID).Err()
}
