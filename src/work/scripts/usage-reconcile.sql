-- Read-only model usage and dispatch reconciliation input; it never repairs rows.
SELECT 'ctx_org=' || set_config('app.org_id', :'org', false);

SELECT 'gauge=succeeded_model_without_usage_fact value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.operation o
          WHERE o.org_id = :'org' AND current_setting('app.org_id') = :'org' AND o.kind = 'model' AND o.state = 'succeeded'
            AND NOT EXISTS (SELECT 1 FROM work.operation_usage_fact f
                             WHERE f.org_id = o.org_id AND f.operation_id = o.id))::text
    UNION ALL
    SELECT 'gauge=unknown_model_ops value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.operation
          WHERE org_id = :'org' AND current_setting('app.org_id') = :'org' AND kind = 'model' AND state = 'unknown')::text
    UNION ALL
    SELECT 'gauge=consumed_without_receipt value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.dispatch_delivery
          WHERE org_id = :'org' AND current_setting('app.org_id') = :'org' AND gate_state = 'consumed')::text
    UNION ALL
    SELECT 'gauge=stale_unknown_model_ops value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.operation
          WHERE org_id = :'org' AND current_setting('app.org_id') = :'org' AND kind = 'model' AND state = 'unknown'
            AND created_at < now() - make_interval(hours => :stale_hours))::text
    UNION ALL
    SELECT 'gauge=stale_consumed_without_receipt value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.dispatch_delivery
          WHERE org_id = :'org' AND current_setting('app.org_id') = :'org' AND gate_state = 'consumed'
            AND created_at < now() - make_interval(hours => :stale_hours))::text
    UNION ALL
    SELECT 'gauge=terminal_held_reservations value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.quota_reservation r
          JOIN work.operation o ON o.org_id = r.org_id AND o.id = r.operation_id
          WHERE r.org_id = :'org' AND current_setting('app.org_id') = :'org' AND r.state IN ('held', 'unknown')
            AND o.state IN ('succeeded', 'failed', 'canceled', 'reconciled'))::text
    UNION ALL
    SELECT 'gauge=usage_facts value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.operation_usage_fact WHERE org_id = :'org' AND current_setting('app.org_id') = :'org')::text
    UNION ALL
    SELECT 'gauge=counted_usage_facts value=' || (
         SELECT count(*) FILTER (WHERE current_setting('app.org_id') = :'org') FROM work.operation_usage_fact
          WHERE org_id = :'org' AND current_setting('app.org_id') = :'org' AND counted_in_usage_daily)::text;

SELECT 'missing_fact=' || o.id || ' run_id=' || o.run_id ||
       ' created_at=' || to_char(o.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
  FROM work.operation o
 WHERE o.org_id = :'org' AND current_setting('app.org_id') = :'org' AND o.kind = 'model' AND o.state = 'succeeded'
   AND NOT EXISTS (SELECT 1 FROM work.operation_usage_fact f
                    WHERE f.org_id = o.org_id AND f.operation_id = o.id)
 ORDER BY o.created_at;
SELECT 'unknown_op=' || o.id || ' run_id=' || o.run_id ||
       ' created_at=' || to_char(o.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
  FROM work.operation o
 WHERE o.org_id = :'org' AND current_setting('app.org_id') = :'org' AND o.kind = 'model' AND o.state = 'unknown'
 ORDER BY o.created_at;
SELECT 'consumed_no_receipt=' || d.operation_id ||
       ' created_at=' || to_char(d.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
  FROM work.dispatch_delivery d
 WHERE d.org_id = :'org' AND d.gate_state = 'consumed'
 ORDER BY d.created_at;
