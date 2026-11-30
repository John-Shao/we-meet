SELECT 'ctx_org=' || set_config('app.org_id', :'org', false);
SELECT 'gauge=content_shreds_claimed=' || count(*)
FROM work.claim_content_shred(:'org', :'owner', :limit, :lease_seconds); -- schema-ref-exempt: set-returning domain claim
