-- 020: balance_ledger call_id index. HasLedgerForCall — the CDR
-- redelivery guard ("has this call already written its settle row?")
-- filters balance_ledger by call_id with no index behind it: a
-- parallel seq scan of the WHOLE append-only ledger on every
-- redelivery check, growing forever (measured on 300k synthetic rows:
-- parallel seq scan, ~8MB read per probe). call_id is only set on
-- call-driven rows; a plain btree keeps every future call_id lookup
-- covered too (topup rows carry NULL, which the query never asks for).
CREATE INDEX IF NOT EXISTS idx_ledger_call ON balance_ledger (call_id);
