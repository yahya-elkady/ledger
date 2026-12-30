\echo '== charges vs distinct idempotency keys (must match)'
SELECT count(*) AS charges, count(DISTINCT idempotency_key) AS distinct_keys,
       count(DISTINCT processor_charge_id) AS distinct_processor_ids FROM charges;
\echo '== keys with more than one row (must be empty)'
SELECT idempotency_key, count(*) FROM charges GROUP BY 1 HAVING count(*) > 1 LIMIT 20;
\echo '== slowest statements by total time'
SELECT calls, round(mean_exec_time::numeric, 3) AS mean_ms, round(total_exec_time::numeric) AS total_ms,
       left(regexp_replace(query, '\s+', ' ', 'g'), 110) AS query
FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 12;
\echo '== list query plan'
EXPLAIN (ANALYZE, BUFFERS) SELECT * FROM charges
WHERE merchant_id = (SELECT merchant_id FROM charges GROUP BY 1 ORDER BY count(*) DESC LIMIT 1)
  AND mode = 'test' AND deleted_at IS NULL ORDER BY created_at DESC, id DESC LIMIT 21;
