SET ROLE work_owner;

CREATE TYPE work.content_rekey_claim AS (
  object_id text,
  registry_id uuid,
  content_ref text,
  lease_id uuid,
  fence bigint,
  key_version int,
  target_key_version int
);

CREATE FUNCTION work.claim_content_rekey(
  p_org_id text,
  p_owner text,
  p_limit int,
  p_lease_seconds int,
  p_target_version int
) RETURNS SETOF work.content_rekey_claim
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  obj work.content_object%ROWTYPE;
  lease uuid;
  event_id uuid;
  processed_count int := 0;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_owner IS NULL OR length(btrim(p_owner)) NOT BETWEEN 1 AND 128
     OR p_limit IS NULL OR p_limit NOT BETWEEN 1 AND 100
     OR p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 5 AND 300
     OR p_target_version IS NULL OR p_target_version <= 0 THEN
    RAISE EXCEPTION 'invalid_content_rekey_claim' USING ERRCODE = '22023';
  END IF;
  LOOP
    SELECT o.* INTO obj
    FROM work.content_object o
    WHERE o.org_id = p_org_id
      AND (
        (o.state = 'active' AND o.key_version < p_target_version
         AND NOT work.content_object_has_live_shred_event(p_org_id, o.object_id)
         AND NOT EXISTS (
           SELECT 1 FROM work.outbox live
           WHERE live.org_id = p_org_id
             AND live.aggregate_type = 'content'
             AND live.payload ->> 'kind' = 'content_rekey'
             AND live.payload ->> 'object_id' = o.object_id
             AND live.delivered_at IS NULL
             AND live.dead_lettered_at IS NULL
         ))
        OR (
          o.state = 'rekeying'
          AND o.lease_until <= now()
          AND EXISTS (
            SELECT 1 FROM work.outbox dead
            WHERE dead.org_id = p_org_id
              AND dead.aggregate_type = 'content'
              AND dead.payload ->> 'kind' = 'content_rekey'
              AND dead.payload ->> 'registry_id' = o.id::text
              AND dead.payload ->> 'lease_id' = o.lease_id::text
              AND (dead.payload ->> 'fence')::bigint = o.fence
              AND dead.dead_lettered_at IS NOT NULL
          )
        )
      )
    ORDER BY o.key_version, o.id
    LIMIT 1
    FOR UPDATE OF o SKIP LOCKED;
    EXIT WHEN NOT FOUND;

    IF obj.state = 'rekeying' THEN
      IF obj.lease_until > now() OR NOT EXISTS (
        SELECT 1 FROM work.outbox dead
        WHERE dead.org_id = p_org_id
          AND dead.aggregate_type = 'content'
          AND dead.payload ->> 'kind' = 'content_rekey'
          AND dead.payload ->> 'registry_id' = obj.id::text
          AND dead.payload ->> 'lease_id' = obj.lease_id::text
          AND (dead.payload ->> 'fence')::bigint = obj.fence
          AND dead.dead_lettered_at IS NOT NULL
      ) THEN
        CONTINUE;
      END IF;
      UPDATE work.content_object
        SET state = 'repair_required', lease_id = NULL, lease_until = NULL, updated_at = now()
        WHERE id = obj.id;
      processed_count := processed_count + 1;
      EXIT WHEN processed_count >= p_limit;
      CONTINUE;
    END IF;

    IF obj.key_version >= p_target_version THEN
      CONTINUE;
    END IF;
    lease := gen_random_uuid();
    event_id := gen_random_uuid();
    UPDATE work.content_object
      SET state = 'rekeying', lease_id = lease,
          lease_until = now() + make_interval(secs => p_lease_seconds),
          fence = fence + 1, updated_at = now()
      WHERE id = obj.id;
    INSERT INTO work.outbox (org_id, aggregate_type, aggregate_id, event_id, payload)
    VALUES (p_org_id, 'content', event_id, event_id,
      jsonb_build_object('kind', 'content_rekey', 'object_id', obj.object_id,
        'registry_id', obj.id, 'content_ref', obj.canonical_ref, 'lease_id', lease,
        'fence', obj.fence + 1, 'key_version', obj.key_version,
        'target_key_version', p_target_version));
    RETURN QUERY SELECT obj.object_id, obj.id, obj.canonical_ref, lease, obj.fence + 1,
      obj.key_version, p_target_version;
    processed_count := processed_count + 1;
    EXIT WHEN processed_count >= p_limit;
  END LOOP;
END;
$$;

CREATE FUNCTION work.renew_content_rekey_lease(
  p_org_id text,
  p_registry_id uuid,
  p_lease_id uuid,
  p_fence bigint,
  p_lease_seconds int
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  obj work.content_object%ROWTYPE;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 5 AND 600 THEN
    RAISE EXCEPTION 'invalid_content_rekey_claim' USING ERRCODE = '22023';
  END IF;
  SELECT * INTO obj FROM work.content_object
    WHERE org_id = p_org_id AND id = p_registry_id FOR UPDATE;
  IF NOT FOUND OR obj.state <> 'rekeying' OR obj.lease_id IS DISTINCT FROM p_lease_id
     OR obj.fence IS DISTINCT FROM p_fence THEN
    RETURN false;
  END IF;
  UPDATE work.content_object
    SET lease_until = now() + make_interval(secs => p_lease_seconds), updated_at = now()
    WHERE id = obj.id;
  RETURN true;
END;
$$;

CREATE FUNCTION work.complete_content_rekey(
  p_org_id text,
  p_registry_id uuid,
  p_lease_id uuid,
  p_fence bigint,
  p_target_version int
) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  obj work.content_object%ROWTYPE;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_target_version IS NULL OR p_target_version <= 0 THEN
    RAISE EXCEPTION 'invalid_content_rekey_claim' USING ERRCODE = '22023';
  END IF;
  SELECT * INTO obj FROM work.content_object
    WHERE org_id = p_org_id AND id = p_registry_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'content_object_not_found' USING ERRCODE = 'P0002';
  END IF;
  IF obj.state = 'active' AND obj.key_version >= p_target_version THEN
    RETURN 'idempotent';
  END IF;
  IF obj.state <> 'rekeying' OR obj.lease_id IS DISTINCT FROM p_lease_id
     OR obj.fence IS DISTINCT FROM p_fence THEN
    RAISE EXCEPTION 'content_lease_lost' USING ERRCODE = 'P0001';
  END IF;
  UPDATE work.content_object
    SET state = 'active', key_version = GREATEST(key_version, p_target_version),
        lease_id = NULL, lease_until = NULL, updated_at = now()
    WHERE id = obj.id;
  RETURN 'completed';
END;
$$;

CREATE FUNCTION work.retry_content_rekeys(
  p_org_id text,
  p_owner text,
  p_limit int
) RETURNS int
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  retried int;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_owner IS NULL OR length(btrim(p_owner)) NOT BETWEEN 1 AND 128
     OR p_limit IS NULL OR p_limit NOT BETWEEN 1 AND 100 THEN
    RAISE EXCEPTION 'invalid_content_repair_retry' USING ERRCODE = '22023';
  END IF;
  WITH candidates AS (
    SELECT id FROM work.content_object
    WHERE org_id = p_org_id AND state = 'repair_required'
    ORDER BY updated_at, id
    LIMIT p_limit
    FOR UPDATE SKIP LOCKED
  )
  UPDATE work.content_object obj
    SET state = 'active', updated_at = now()
    FROM candidates
    WHERE obj.id = candidates.id;
  GET DIAGNOSTICS retried = ROW_COUNT;
  RETURN retried;
END;
$$;

CREATE FUNCTION work.content_object_rekey_in_progress(p_org_id text, p_content_ref text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_content_ref IS NULL OR p_content_ref NOT LIKE 'content://work/%' THEN
    RAISE EXCEPTION 'invalid_content_ref' USING ERRCODE = '22023';
  END IF;
  RETURN EXISTS (
    SELECT 1 FROM work.content_object
    WHERE org_id = p_org_id
      AND object_id = work.content_ref_object_id(p_content_ref)
      AND state = 'rekeying'
  );
END;
$$;

CREATE UNIQUE INDEX work_outbox_content_rekey_object_unique
  ON work.outbox (org_id, (payload ->> 'object_id'))
  WHERE aggregate_type = 'content' AND payload ->> 'kind' = 'content_rekey'
    AND delivered_at IS NULL AND dead_lettered_at IS NULL;

REVOKE ALL ON FUNCTION work.claim_content_rekey(text, text, integer, integer, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.renew_content_rekey_lease(text, uuid, uuid, bigint, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.complete_content_rekey(text, uuid, uuid, bigint, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.retry_content_rekeys(text, text, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.content_object_rekey_in_progress(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION work.claim_content_rekey(text, text, integer, integer, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.renew_content_rekey_lease(text, uuid, uuid, bigint, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.complete_content_rekey(text, uuid, uuid, bigint, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.retry_content_rekeys(text, text, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.content_object_rekey_in_progress(text, text) TO work_worker;

RESET ROLE;
