// call_meta.go: Redis-backed call settlement metadata for cross-replica
// BYE. Live Interim/teardown stay on the owning replica's map; this
// store is the money+admission fallback when LB stickiness fails or the
// owner crashes mid-call.
package callcore

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/billingdomain/rate"
	"github.com/gvos-io/gvos-core/internal/shared/rds"
)

const callMetaTTL = 15 * time.Minute

// Settle locks only need to cover the dual-End race window (owner +
// peer BYE). Reusing callMetaTTL (15m) left ~10k callsettled keys after
// a few minutes of 40–400 CPS load; 2m is ample for LB skew + retry.
const callSettledTTL = 2 * time.Minute

func callMetaKey(callID string) string { return rds.Prefix + "callmeta:" + callID }

// callSettledKey names the settle lock after ONE call instance
// (Call-ID + start millisecond) instead of the bare Call-ID. Gear
// that reuses Call-IDs for consecutive calls used to have the second
// call's End refused as "already settled" inside the TTL: its lock and
// accruals were then neither refunded nor charged, and no CDR existed.
func callSettledKey(callID string, startMs int64) string {
	return fmt.Sprintf("%scallsettled:%s:%d", rds.Prefix, callID, startMs)
}

// CallMeta is the minimal billing snapshot another replica needs to
// settle a call it never saw locally.
type CallMeta struct {
	AccountID string
	Dest      string
	StartUnix int64
	StartMs   int64 // start instant (ms): identifies the call instance
	AnswerMs  int64 // 200 OK epoch-ms, 0 = not answered; parked by whichever replica saw it
	Lock      money.Amount
	Accrued   money.Amount
	Prefix    string
	Price     money.Amount
	InitDur   int
	StepDur   int
	MinDur    int
	Recorded  bool
	Direction string // "" = out (legacy), "in" = callee-billed inbound
	GatewayID string // outbound carrier leg when known
}

// CallMetaStore persists CallMeta in Redis.
type CallMetaStore struct {
	rdb *rds.Client
}

// NewCallMetaStore wires the store.
func NewCallMetaStore(c *rds.Client) *CallMetaStore { return &CallMetaStore{rdb: c} }

// putMetaScript writes the call snapshot unless this call instance is
// already settled. A late Start tail (the second put, or a goroutine
// that lost the race with End) must not recreate callmeta: the settle
// lock lives 2 minutes and the recreated hash lived 15, so a replayed
// BYE after the lock expired charged the call again.
// KEYS[1] = callmeta, KEYS[2] = callsettled for this start_ms.
var putMetaScript = rds.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
  return 0
end
redis.call('HSET', KEYS[1],
  'account_id', ARGV[1],
  'dest', ARGV[2],
  'start', ARGV[3],
  'start_ms', ARGV[4],
  'lock', ARGV[5],
  'accrued', ARGV[6],
  'prefix', ARGV[7],
  'price', ARGV[8],
  'init_dur', ARGV[9],
  'step_dur', ARGV[10],
  'min_dur', ARGV[11],
  'recorded', ARGV[12],
  'direction', ARGV[13],
  'gateway', ARGV[14])
redis.call('EXPIRE', KEYS[1], ARGV[15])
return 1
`)

// Put writes (or refreshes) meta for an in-progress call. It never
// touches answer_ms: the start write runs off the hot path and could
// land after a peer parked the answer (TouchAnswer), resetting it.
// A settled call instance is left alone.
func (s *CallMetaStore) Put(ctx context.Context, callID string, m CallMeta) error {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	startMs := m.StartMs
	if startMs == 0 {
		startMs = m.StartUnix * 1000
	}
	_, err := putMetaScript.Run(ctx, s.rdb,
		[]string{callMetaKey(callID), callSettledKey(callID, startMs)},
		m.AccountID, m.Dest, m.StartUnix, startMs,
		int64(m.Lock), int64(m.Accrued), m.Prefix, int64(m.Price),
		m.InitDur, m.StepDur, m.MinDur, boolInt(m.Recorded),
		m.Direction, m.GatewayID, int(callMetaTTL/time.Second))
	return err
}

// touchFieldScript updates one hash field on a live call. A missing
// key is not recreated (HSET on a deleted key used to resurrect a
// partial hash after End), and a settled instance is not touched.
// KEYS[1] = callmeta. ARGV = field, value, settled-key prefix, ttl.
var touchFieldScript = rds.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
  return 0
end
local sms = redis.call('HGET', KEYS[1], 'start_ms')
if not sms or sms == '' or sms == '0' then
  local st = redis.call('HGET', KEYS[1], 'start')
  if st then sms = tostring(tonumber(st) * 1000) end
end
if sms and redis.call('EXISTS', ARGV[3] .. sms) == 1 then
  return 0
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
redis.call('EXPIRE', KEYS[1], ARGV[4])
return 1
`)

func (s *CallMetaStore) touchField(ctx context.Context, callID, field string, value int64) error {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	_, err := touchFieldScript.Run(ctx, s.rdb, []string{callMetaKey(callID)},
		field, value, callSettledPrefix(callID), int(callMetaTTL/time.Second))
	return err
}

func callSettledPrefix(callID string) string {
	return fmt.Sprintf("%scallsettled:%s:", rds.Prefix, callID)
}

// TouchAnswer parks the 200 OK instant on the shared meta. The replica
// that owns the call may never see the answer itself (HTTP tier behind
// an LB without Call-ID stickiness); its interim loop adopts it.
func (s *CallMetaStore) TouchAnswer(ctx context.Context, callID string, answerMs int64) error {
	return s.touchField(ctx, callID, "answer_ms", answerMs)
}

// Answered reports the parked answer instant (ok=false when the call
// has no answer on record, or has no meta at all).
func (s *CallMetaStore) Answered(ctx context.Context, callID string) (int64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	v, err := s.rdb.Raw().HGet(ctx, callMetaKey(callID), "answer_ms").Result()
	if err == redis.Nil {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("answer_ms %q: %w", v, err)
	}
	return ms, ms > 0, nil
}

// TouchAccrued updates only the accrued field (Interim path).
func (s *CallMetaStore) TouchAccrued(ctx context.Context, callID string, accrued money.Amount) error {
	return s.touchField(ctx, callID, "accrued", int64(accrued))
}

// Delete drops meta after a local End.
func (s *CallMetaStore) Delete(ctx context.Context, callID string) error {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	return s.rdb.Raw().Del(ctx, callMetaKey(callID)).Err()
}

// ClaimSettle SETNXs a settle lock so only one replica finalizes money
// for this call instance (owner End racing a peer remote-settle).
func (s *CallMetaStore) ClaimSettle(ctx context.Context, callID string, startMs int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	return s.rdb.Raw().SetNX(ctx, callSettledKey(callID, startMs), "1", callSettledTTL).Result()
}

// takeSettleScript claims the settle lock and deletes meta in one
// Redis tick. Two peers HGETALL-then-DEL used to both observe the
// hash. Losing the SETNX leaves the hash for the owner, who already
// holds (or is about to hold) the lock and settles from local state.
// KEYS[1] = callmeta. ARGV[1] = settled-key prefix, ARGV[2] = ttl.
var takeSettleScript = rds.NewScript(`
local v = redis.call('HGETALL', KEYS[1])
if #v == 0 then
  return {}
end
local sms = '0'
local start = '0'
for i = 1, #v, 2 do
  if v[i] == 'start_ms' then sms = v[i+1] end
  if v[i] == 'start' then start = v[i+1] end
end
if not sms or sms == '' or sms == '0' then
  sms = tostring((tonumber(start) or 0) * 1000)
end
local sk = ARGV[1] .. sms
if redis.call('SETNX', sk, '1') == 0 then
  return {}
end
redis.call('EXPIRE', sk, tonumber(ARGV[2]))
redis.call('DEL', KEYS[1])
return v
`)

// TakeForSettle atomically claims this call instance and returns its
// meta. ok is false when there is no meta or another settler already
// owns the lock (the hash is left in place in that case).
func (s *CallMetaStore) TakeForSettle(ctx context.Context, callID string) (CallMeta, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, rds.CallTimeout)
	defer cancel()
	res, err := takeSettleScript.Run(ctx, s.rdb, []string{callMetaKey(callID)},
		callSettledPrefix(callID), int(callSettledTTL/time.Second))
	if err != nil {
		return CallMeta{}, false, err
	}
	vals, ok := luaStringMap(res)
	if !ok || len(vals) == 0 {
		return CallMeta{}, false, nil
	}
	m, err := parseCallMeta(vals)
	if err != nil {
		return CallMeta{}, false, err
	}
	return m, true, nil
}

// luaStringMap flattens a Lua array reply (k1,v1,k2,v2) into a map.
func luaStringMap(res any) (map[string]string, bool) {
	arr, ok := res.([]any)
	if !ok || len(arr) == 0 {
		return nil, ok
	}
	out := make(map[string]string, len(arr)/2)
	for i := 0; i+1 < len(arr); i += 2 {
		k, _ := arr[i].(string)
		v, _ := arr[i+1].(string)
		if k == "" {
			continue
		}
		out[k] = v
	}
	return out, true
}

func (m CallMeta) Entry() *rate.Entry {
	if m.Prefix == "" && m.Price == 0 {
		return nil
	}
	return &rate.Entry{
		Prefix:  m.Prefix,
		Price:   m.Price,
		InitDur: m.InitDur,
		StepDur: m.StepDur,
		MinDur:  m.MinDur,
	}
}

func parseCallMeta(vals map[string]string) (CallMeta, error) {
	var m CallMeta
	m.AccountID = vals["account_id"]
	m.Dest = vals["dest"]
	m.Prefix = vals["prefix"]
	m.Recorded = vals["recorded"] == "1"
	var err error
	if m.StartUnix, err = strconv.ParseInt(vals["start"], 10, 64); err != nil {
		return m, fmt.Errorf("start: %w", err)
	}
	if v, err := strconv.ParseInt(vals["start_ms"], 10, 64); err == nil && v > 0 {
		m.StartMs = v
	}
	if m.StartMs == 0 {
		m.StartMs = m.StartUnix * 1000 // meta written before start_ms existed
	}
	if v, err := strconv.ParseInt(vals["answer_ms"], 10, 64); err == nil {
		m.AnswerMs = v
	}
	if v, err := strconv.ParseInt(vals["lock"], 10, 64); err == nil {
		m.Lock = money.Amount(v)
	}
	if v, err := strconv.ParseInt(vals["accrued"], 10, 64); err == nil {
		m.Accrued = money.Amount(v)
	}
	if v, err := strconv.ParseInt(vals["price"], 10, 64); err == nil {
		m.Price = money.Amount(v)
	}
	m.InitDur, _ = strconv.Atoi(vals["init_dur"])
	m.StepDur, _ = strconv.Atoi(vals["step_dur"])
	m.MinDur, _ = strconv.Atoi(vals["min_dur"])
	// Optional fields: absent on meta written before DIDs shipped.
	m.Direction = vals["direction"]
	m.GatewayID = vals["gateway"]
	if m.AccountID == "" {
		return m, fmt.Errorf("empty account_id")
	}
	return m, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
