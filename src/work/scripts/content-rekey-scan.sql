BEGIN;
SELECT 'ctx_org=' || set_config('app.org_id', :'org', true);
SELECT 'gauge=content_repairs_retried=' || CASE WHEN :'retry_repairs' = '1'
  THEN work.retry_content_rekeys(:'org', :'owner', :limit)
  ELSE 0 END; -- schema-ref-exempt: set-returning domain retry
SELECT 'gauge=content_rekeys_claimed=' || count(*)
FROM work.claim_content_rekey(:'org', :'owner', :limit, :lease_seconds, :target_version); -- schema-ref-exempt: set-returning domain claim
COMMIT;
