-- Read-only Content Store reconciliation input; it never expires, shreds, or deletes.
SELECT 'ctx_org=' || set_config('app.org_id', :'org', false);

SELECT 'gauge=content_refs value=' || count(*)::text
  FROM (SELECT work.list_content_refs(:'org') AS x) refs;
SELECT 'gauge=content_ref_ids value=' || count(DISTINCT x)::text
  FROM (SELECT work.list_content_refs(:'org') AS x) refs;
SELECT 'gauge=content_shared_refs value=' || count(*)::text
  FROM (
    SELECT x FROM (SELECT work.list_content_refs(:'org') AS x) refs
    GROUP BY x HAVING count(*) > 1
  ) shared_refs;
SELECT 'gauge=shred_stuck value=' || count(*)::text
  FROM work.outbox o
 WHERE o.aggregate_type = 'content'
   AND o.payload->>'kind' = 'content_shred'
   AND o.delivered_at IS NULL
   AND o.created_at < now() - make_interval(mins => :grace_minutes);

SELECT 'refid=' || x FROM (SELECT work.list_content_refs(:'org') AS x) refs;
