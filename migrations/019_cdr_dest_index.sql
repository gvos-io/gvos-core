-- 019: CDR dest index (scale-bench finding #1, docs/bench/
-- scale-data-report-2026-11-30.md). The dest-exact filter face
-- (/v1/admin/cdrs?dest=) had no index — at 62.8M rows that is a
-- parallel seq scan across every partition, measured 125s. A plain
-- btree on (dest, start_time DESC) turns it into an index probe.
CREATE INDEX IF NOT EXISTS idx_cdr_dest ON cdr (dest, start_time DESC);
