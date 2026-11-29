-- 018: CDR keyset-query index. The admin/tenant CDR history faces page
-- on (start_time, id) DESC — the keyset design's whole point is to
-- avoid the sort, but no index carried that key (the PK is (id,
-- start_time), useless for a start_time-leading order). Every page
-- was a 46ms 4.6k-buffer top-N sort over 155k+ rows; at 32 pool
-- connections that is a hard ~700 qps ceiling — found by the API
-- bench (2026-11-29): 800 rps drove p95 to the 10s client timeout.
CREATE INDEX IF NOT EXISTS idx_cdr_keyset ON cdr (start_time DESC, id DESC);
