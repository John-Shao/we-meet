SET ROLE work_owner;

CREATE TABLE work.content_object (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  org_id text NOT NULL REFERENCES work.org(id),
  object_id text NOT NULL CHECK (object_id ~ '^[0-9a-f]{32}$'),
  canonical_ref text NOT NULL CHECK (canonical_ref LIKE 'content://work/%' AND length(canonical_ref) <= 512),
  expires_at timestamptz,
  key_version int NOT NULL DEFAULT 1 CHECK (key_version > 0),
  state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'shredding', 'shredded', 'rekeying', 'repair_required')),
  lease_id uuid,
  lease_until timestamptz,
  fence bigint NOT NULL DEFAULT 0 CHECK (fence >= 0),
  shred_event_id uuid,
  shredded_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT content_object_identity_unique UNIQUE (org_id, object_id),
  CONSTRAINT content_object_lease_shape CHECK (
    (state IN ('shredding', 'rekeying')) = (lease_id IS NOT NULL AND lease_until IS NOT NULL)
  ),
  CONSTRAINT content_object_shred_shape CHECK (
    (state IN ('shredding', 'shredded')) = (shred_event_id IS NOT NULL)
  ),
  CONSTRAINT content_object_shredded_shape CHECK (
    state <> 'shredded' OR shredded_at IS NOT NULL
  )
);

ALTER TABLE work.content_object ENABLE ROW LEVEL SECURITY;
ALTER TABLE work.content_object FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON work.content_object
  USING (org_id = current_setting('app.org_id', true))
  WITH CHECK (org_id = current_setting('app.org_id', true));

CREATE INDEX content_object_expiry ON work.content_object(org_id, expires_at)
  WHERE state = 'active' AND expires_at IS NOT NULL;
CREATE INDEX content_object_rekey ON work.content_object(org_id, key_version)
  WHERE state IN ('active', 'rekeying');
CREATE INDEX content_object_lease ON work.content_object(org_id, state, lease_until)
  WHERE state IN ('shredding', 'rekeying');

CREATE FUNCTION work.content_ref_object_id(p_content_ref text) RETURNS text
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
  object_id text;
BEGIN
  IF p_content_ref NOT LIKE 'content://work/%' THEN
    RAISE EXCEPTION 'invalid_content_ref' USING ERRCODE = '22023';
  END IF;
  object_id := split_part(regexp_replace(p_content_ref, '^content://work/[^/]*/', ''), '?', 1);
  IF object_id !~ '^[0-9a-f]{32}$' THEN
    RAISE EXCEPTION 'invalid_content_ref' USING ERRCODE = '22023';
  END IF;
  RETURN object_id;
END;
$$;

CREATE FUNCTION work.content_ref_key_version(p_content_ref text) RETURNS int
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
  version_text text;
  version int;
BEGIN
  IF position('?' in p_content_ref) > 0 THEN
    IF p_content_ref !~ '^[^?]*\?v=[0-9]+$' THEN
      RAISE EXCEPTION 'invalid_content_key_version' USING ERRCODE = '22023';
    END IF;
    version_text := substring(p_content_ref from '\?v=([0-9]+)$');
  ELSE
    RETURN 1;
  END IF;
  version := version_text::int;
  IF version <= 0 THEN
    RAISE EXCEPTION 'invalid_content_key_version' USING ERRCODE = '22023';
  END IF;
  RETURN version;
END;
$$;

CREATE FUNCTION work.content_ref_org_id(p_content_ref text) RETURNS text
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
  segment text;
  encoded text := '';
  ch text;
  hex text;
  i int;
BEGIN
  segment := substring(p_content_ref from '^content://work/([^/]*)/');
  IF segment IS NULL OR segment = '' THEN
    RAISE EXCEPTION 'invalid_content_ref' USING ERRCODE = '22023';
  END IF;
  i := 1;
  WHILE i <= length(segment) LOOP
    ch := substr(segment, i, 1);
    IF ch = '%' THEN
      hex := substr(segment, i + 1, 2);
      IF hex !~ '^[0-9A-Fa-f]{2}$' THEN
        RAISE EXCEPTION 'invalid_content_ref' USING ERRCODE = '22023';
      END IF;
      encoded := encoded || hex;
      i := i + 3;
    ELSE
      encoded := encoded || encode(convert_to(ch, 'UTF8'), 'hex');
      i := i + 1;
    END IF;
  END LOOP;
  RETURN convert_from(decode(encoded, 'hex'), 'UTF8');
END;
$$;

CREATE FUNCTION work.content_object_validate_ref() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
BEGIN
  IF work.content_ref_org_id(NEW.canonical_ref) IS DISTINCT FROM NEW.org_id THEN
    RAISE EXCEPTION 'content_ref_org_mismatch' USING ERRCODE = 'P0001';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER content_object_validate_ref
BEFORE INSERT OR UPDATE OF canonical_ref, org_id ON work.content_object
FOR EACH ROW EXECUTE FUNCTION work.content_object_validate_ref();

CREATE FUNCTION work.register_content_object(
  p_org_id text,
  p_object_id text,
  p_content_ref text,
  p_expires_at timestamptz,
  p_key_version int
) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  existing work.content_object%ROWTYPE;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_object_id IS NULL OR p_object_id !~ '^[0-9a-f]{32}$'
     OR p_content_ref IS NULL OR p_content_ref NOT LIKE 'content://work/%'
     OR length(p_content_ref) > 512
     OR work.content_ref_object_id(p_content_ref) IS DISTINCT FROM p_object_id THEN
    RAISE EXCEPTION 'invalid_content_object' USING ERRCODE = '22023';
  END IF;
  IF p_key_version IS NULL THEN
    p_key_version := work.content_ref_key_version(p_content_ref);
  END IF;
  IF p_key_version <= 0 OR p_key_version <> work.content_ref_key_version(p_content_ref) THEN
    RAISE EXCEPTION 'invalid_content_key_version' USING ERRCODE = '22023';
  END IF;
  INSERT INTO work.content_object (org_id, object_id, canonical_ref, expires_at, key_version)
  VALUES (p_org_id, p_object_id, p_content_ref, p_expires_at, p_key_version)
  ON CONFLICT (org_id, object_id) DO NOTHING;
  SELECT * INTO existing FROM work.content_object
    WHERE org_id = p_org_id AND object_id = p_object_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'content_object_unavailable' USING ERRCODE = 'P0001';
  END IF;
  IF existing.state IN ('shredding', 'shredded', 'repair_required') THEN
    RAISE EXCEPTION 'content_object_unavailable' USING ERRCODE = 'P0001';
  END IF;
  UPDATE work.content_object
    SET canonical_ref = LEAST(canonical_ref, p_content_ref),
        expires_at = CASE
          WHEN expires_at IS NULL THEN p_expires_at
          WHEN p_expires_at IS NULL THEN expires_at
          ELSE GREATEST(expires_at, p_expires_at)
        END,
        key_version = GREATEST(key_version, p_key_version),
        updated_at = now()
    WHERE id = existing.id;
END;
$$;

CREATE FUNCTION work.register_content_object_from_ref() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  content_ref text;
  org_id text;
  expires_at timestamptz;
  previous_org text;
BEGIN
  content_ref := to_jsonb(NEW) ->> TG_ARGV[0];
  IF content_ref IS NULL OR content_ref NOT LIKE 'content://work/%' THEN
    RETURN NEW;
  END IF;
  org_id := to_jsonb(NEW) ->> 'org_id';
  previous_org := current_setting('app.org_id', true);
  IF previous_org IS NOT NULL AND previous_org <> '' AND previous_org <> org_id THEN
    RAISE EXCEPTION 'org_context_mismatch' USING ERRCODE = 'P0001';
  END IF;
  PERFORM set_config('app.org_id', org_id, true);
  IF TG_NARGS > 1 THEN
    expires_at := (to_jsonb(NEW) ->> TG_ARGV[1])::timestamptz;
  END IF;
  PERFORM work.register_content_object(org_id, work.content_ref_object_id(content_ref), content_ref, expires_at, NULL);
  PERFORM set_config('app.org_id', COALESCE(previous_org, ''), true);
  RETURN NEW;
END;
$$;

CREATE FUNCTION work.content_object_has_live_holder(p_org_id text, p_object_id text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_object_id IS NULL OR p_object_id !~ '^[0-9a-f]{32}$' THEN
    RAISE EXCEPTION 'invalid_content_object' USING ERRCODE = '22023';
  END IF;
  RETURN EXISTS (
    SELECT 1 FROM work.audit_export e
     WHERE e.org_id = p_org_id AND e.content_ref LIKE 'content://work/%'
       AND work.content_ref_object_id(e.content_ref) = p_object_id
  ) OR EXISTS (
    SELECT 1 FROM work.input_object i
     WHERE i.org_id = p_org_id AND i.deleted_at IS NULL
       AND i.content_ref LIKE 'content://work/%'
       AND work.content_ref_object_id(i.content_ref) = p_object_id
  ) OR EXISTS (
    SELECT 1 FROM work.artifact_version v
    JOIN work.artifact a ON a.id = v.artifact_id AND a.org_id = v.org_id
    WHERE v.org_id = p_org_id AND a.deleted_at IS NULL
      AND v.content_ref LIKE 'content://work/%'
      AND work.content_ref_object_id(v.content_ref) = p_object_id
  ) OR EXISTS (
    SELECT 1 FROM work.content_reference c
    WHERE c.org_id = p_org_id AND c.tombstoned_at IS NULL
      AND c.content_ref LIKE 'content://work/%'
      AND work.content_ref_object_id(c.content_ref) = p_object_id
  ) OR EXISTS (
    SELECT 1 FROM work.runtime_execution x
    WHERE x.org_id = p_org_id AND x.intent_ref LIKE 'content://work/%'
      AND work.content_ref_object_id(x.intent_ref) = p_object_id
  ) OR EXISTS (
    SELECT 1 FROM work.dispatch_delivery d
    WHERE d.org_id = p_org_id AND d.receipt_ref LIKE 'content://work/%'
      AND work.content_ref_object_id(d.receipt_ref) = p_object_id
  ) OR EXISTS (
    SELECT 1 FROM work.operation o
    WHERE o.org_id = p_org_id AND o.receipt_ref LIKE 'content://work/%'
      AND work.content_ref_object_id(o.receipt_ref) = p_object_id
  );
END;
$$;

CREATE TYPE work.content_claim AS (
  object_id text,
  registry_id uuid,
  content_ref text,
  lease_id uuid,
  fence bigint,
  expires_at timestamptz,
  key_version int
);

CREATE FUNCTION work.content_object_has_live_shred_event(p_org_id text, p_object_id text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_object_id IS NULL OR p_object_id !~ '^[0-9a-f]{32}$' THEN
    RAISE EXCEPTION 'invalid_content_object' USING ERRCODE = '22023';
  END IF;
  RETURN EXISTS (
    SELECT 1 FROM work.outbox out
    WHERE out.org_id = p_org_id
      AND out.aggregate_type = 'content'
      AND out.dead_lettered_at IS NULL
      AND out.payload ->> 'kind' IN ('content_shred', 'content_shred_lifecycle')
      AND (out.payload ->> 'kind' = 'content_shred_lifecycle' OR out.delivered_at IS NULL)
      AND (
        out.payload ->> 'object_id' = p_object_id
        OR EXISTS (
          SELECT 1 FROM jsonb_array_elements_text(COALESCE(out.payload -> 'content_refs', '[]'::jsonb)) ref
          WHERE ref LIKE 'content://work/%'
            AND work.content_ref_object_id(ref) = p_object_id
        )
      )
  );
END;
$$;

CREATE FUNCTION work.claim_content_shred(
  p_org_id text,
  p_owner text,
  p_limit int,
  p_lease_seconds int
) RETURNS SETOF work.content_claim
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  obj work.content_object%ROWTYPE;
  lease uuid;
  event_id uuid;
  claimed_count int := 0;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  IF p_owner IS NULL OR length(btrim(p_owner)) NOT BETWEEN 1 AND 128
     OR p_limit IS NULL OR p_limit NOT BETWEEN 1 AND 100
     OR p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 5 AND 300 THEN
    RAISE EXCEPTION 'invalid_content_claim' USING ERRCODE = '22023';
  END IF;
  LOOP
    SELECT o.* INTO obj
    FROM work.content_object o
    WHERE o.org_id = p_org_id
      AND (
        (
          o.state = 'active'
          AND o.expires_at <= now()
          AND NOT work.content_object_has_live_holder(p_org_id, o.object_id)
          AND NOT work.content_object_has_live_shred_event(p_org_id, o.object_id)
        )
        OR (
          o.state = 'shredding'
          AND o.lease_until <= now()
          AND EXISTS (
            SELECT 1 FROM work.outbox dead
            WHERE dead.event_id = o.shred_event_id
              AND dead.dead_lettered_at IS NOT NULL
          )
        )
      )
    ORDER BY o.expires_at, o.id
    LIMIT 1
    FOR UPDATE OF o SKIP LOCKED;
    EXIT WHEN NOT FOUND;

    -- The lock wait may hide a newly committed holder from the selection snapshot.
    IF obj.state = 'active' THEN
      IF obj.expires_at IS NULL OR obj.expires_at > now()
         OR work.content_object_has_live_holder(p_org_id, obj.object_id)
         OR work.content_object_has_live_shred_event(p_org_id, obj.object_id) THEN
        CONTINUE;
      END IF;
    ELSIF obj.state = 'shredding' THEN
      IF obj.lease_until IS NULL OR obj.lease_until > now() OR NOT EXISTS (
        SELECT 1 FROM work.outbox dead
        WHERE dead.event_id = obj.shred_event_id
          AND dead.dead_lettered_at IS NOT NULL
      ) THEN
        CONTINUE;
      END IF;
    ELSE
      CONTINUE;
    END IF;

    lease := gen_random_uuid();
    event_id := gen_random_uuid();
    UPDATE work.content_object
      SET state = 'shredding', lease_id = lease, lease_until = now() + make_interval(secs => p_lease_seconds),
          fence = fence + 1, shred_event_id = event_id, updated_at = now()
      WHERE id = obj.id;
    -- A reclaimed attempt gets a fresh aggregate so the dead-lettered predecessor cannot block claim_outbox.
    INSERT INTO work.outbox (org_id, aggregate_type, aggregate_id, event_id, payload)
    VALUES (p_org_id, 'content', event_id, event_id,
      jsonb_build_object('kind', 'content_shred_lifecycle', 'object_id', obj.object_id,
        'registry_id', obj.id, 'content_ref', obj.canonical_ref, 'lease_id', lease, 'fence', obj.fence + 1));
    RETURN QUERY SELECT obj.object_id, obj.id, obj.canonical_ref, lease, obj.fence + 1, obj.expires_at, obj.key_version;
    claimed_count := claimed_count + 1;
    EXIT WHEN claimed_count >= p_limit;
  END LOOP;
END;
$$;

CREATE FUNCTION work.renew_content_shred_lease(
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
  IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 5 AND 300 THEN
    RAISE EXCEPTION 'invalid_content_claim' USING ERRCODE = '22023';
  END IF;
  SELECT * INTO obj FROM work.content_object
    WHERE org_id = p_org_id AND id = p_registry_id FOR UPDATE;
  IF NOT FOUND OR obj.state <> 'shredding' OR obj.lease_id IS DISTINCT FROM p_lease_id
     OR obj.fence IS DISTINCT FROM p_fence THEN
    RETURN false;
  END IF;
  UPDATE work.content_object SET lease_until = now() + make_interval(secs => p_lease_seconds), updated_at = now()
    WHERE id = obj.id;
  RETURN true;
END;
$$;

CREATE FUNCTION work.complete_content_shred(
  p_org_id text,
  p_registry_id uuid,
  p_lease_id uuid,
  p_fence bigint
) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = work, pg_catalog AS $$
DECLARE
  obj work.content_object%ROWTYPE;
BEGIN
  PERFORM work.assert_runtime_context(p_org_id);
  SELECT * INTO obj FROM work.content_object
    WHERE org_id = p_org_id AND id = p_registry_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'content_object_not_found' USING ERRCODE = 'P0002';
  END IF;
  IF obj.state = 'shredded' THEN
    RETURN 'idempotent';
  END IF;
  IF obj.state <> 'shredding' OR obj.lease_id IS DISTINCT FROM p_lease_id
     OR obj.fence IS DISTINCT FROM p_fence THEN
    RAISE EXCEPTION 'content_lease_lost' USING ERRCODE = 'P0001';
  END IF;
  UPDATE work.content_object
    SET state = 'shredded', shredded_at = now(), lease_until = NULL, updated_at = now()
    WHERE id = obj.id;
  RETURN 'completed';
END;
$$;

CREATE UNIQUE INDEX work_outbox_content_object_unique
  ON work.outbox (org_id, (payload ->> 'object_id'))
  WHERE aggregate_type = 'content' AND payload ->> 'kind' = 'content_shred_lifecycle'
    AND dead_lettered_at IS NULL;

ALTER TABLE work.content_object NO FORCE ROW LEVEL SECURITY;
WITH refs AS (
  SELECT e.org_id, e.content_ref, e.expires_at, e.content_hash, e.bytes
  FROM work.audit_export e WHERE e.content_ref LIKE 'content://work/%'
  UNION ALL
  SELECT i.org_id, i.content_ref, i.expires_at, i.content_hash, i.bytes
  FROM work.input_object i WHERE i.content_ref LIKE 'content://work/%'
  UNION ALL
  SELECT v.org_id, v.content_ref, NULL::timestamptz, v.content_hash, v.bytes
  FROM work.artifact_version v WHERE v.content_ref LIKE 'content://work/%'
  UNION ALL
  SELECT c.org_id, c.content_ref, NULL::timestamptz, c.content_hash, c.bytes
  FROM work.content_reference c WHERE c.content_ref LIKE 'content://work/%'
  UNION ALL
  SELECT x.org_id, x.intent_ref, NULL::timestamptz, x.intent_hash, NULL::bigint
  FROM work.runtime_execution x WHERE x.intent_ref LIKE 'content://work/%'
  UNION ALL
  SELECT d.org_id, d.receipt_ref, NULL::timestamptz, d.receipt_hash, NULL::bigint
  FROM work.dispatch_delivery d WHERE d.receipt_ref LIKE 'content://work/%'
  UNION ALL
  SELECT o.org_id, o.receipt_ref, NULL::timestamptz, NULL::text, NULL::bigint
  FROM work.operation o WHERE o.receipt_ref LIKE 'content://work/%'
), normalized AS (
  SELECT org_id, work.content_ref_object_id(content_ref) AS object_id,
         min(content_ref) AS canonical_ref, max(expires_at) AS expires_at,
         max(work.content_ref_key_version(content_ref)) AS key_version
  FROM refs GROUP BY org_id, work.content_ref_object_id(content_ref)
)
INSERT INTO work.content_object (org_id, object_id, canonical_ref, expires_at, key_version)
SELECT org_id, object_id, canonical_ref, expires_at, key_version FROM normalized
ON CONFLICT (org_id, object_id) DO NOTHING;
ALTER TABLE work.content_object FORCE ROW LEVEL SECURITY;

CREATE TRIGGER content_object_register_audit_export
AFTER INSERT OR UPDATE OF content_ref, expires_at ON work.audit_export
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('content_ref', 'expires_at');
CREATE TRIGGER content_object_register_input
AFTER INSERT OR UPDATE OF content_ref, expires_at ON work.input_object
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('content_ref', 'expires_at');
CREATE TRIGGER content_object_register_artifact_version
AFTER INSERT OR UPDATE OF content_ref ON work.artifact_version
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('content_ref');
CREATE TRIGGER content_object_register_reference
AFTER INSERT OR UPDATE OF content_ref ON work.content_reference
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('content_ref');
CREATE TRIGGER content_object_register_execution
AFTER INSERT OR UPDATE OF intent_ref ON work.runtime_execution
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('intent_ref');
CREATE TRIGGER content_object_register_dispatch
AFTER INSERT OR UPDATE OF receipt_ref ON work.dispatch_delivery
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('receipt_ref');
CREATE TRIGGER content_object_register_operation
AFTER INSERT OR UPDATE OF receipt_ref ON work.operation
FOR EACH ROW EXECUTE FUNCTION work.register_content_object_from_ref('receipt_ref');

REVOKE ALL ON FUNCTION work.content_ref_object_id(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.content_ref_key_version(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.content_ref_org_id(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.content_object_validate_ref() FROM PUBLIC;
REVOKE ALL ON FUNCTION work.register_content_object(text, text, text, timestamptz, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.register_content_object_from_ref() FROM PUBLIC;
REVOKE ALL ON FUNCTION work.content_object_has_live_holder(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.content_object_has_live_shred_event(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.claim_content_shred(text, text, integer, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.renew_content_shred_lease(text, uuid, uuid, bigint, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.complete_content_shred(text, uuid, uuid, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION work.register_content_object(text, text, text, timestamptz, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.content_object_has_live_holder(text, text) TO work_worker;
GRANT EXECUTE ON FUNCTION work.claim_content_shred(text, text, integer, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.renew_content_shred_lease(text, uuid, uuid, bigint, integer) TO work_worker;
GRANT EXECUTE ON FUNCTION work.complete_content_shred(text, uuid, uuid, bigint) TO work_worker;

RESET ROLE;
