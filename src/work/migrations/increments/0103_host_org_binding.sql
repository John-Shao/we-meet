-- Explicit Work org <-> Host UUID authority. Existing organizations are never
-- guessed into a mapping: they start unmapped until an operator binds them.
SET ROLE work_owner;

CREATE TABLE work.host_org_binding (
  work_org_id text PRIMARY KEY REFERENCES work.org(id),
  host_org_id uuid,
  governance_scope text NOT NULL CHECK (governance_scope IN ('mapped', 'unmapped')),
  provenance text NOT NULL,
  revision bigint NOT NULL DEFAULT 1,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (host_org_id),
  CONSTRAINT host_org_binding_scope_shape CHECK (
    (governance_scope = 'mapped' AND host_org_id IS NOT NULL)
    OR (governance_scope = 'unmapped' AND host_org_id IS NULL)
  ),
  CONSTRAINT host_org_binding_provenance_shape CHECK (
    octet_length(btrim(provenance)) BETWEEN 1 AND 512
  ),
  CONSTRAINT host_org_binding_revision_positive CHECK (revision >= 1),
  CONSTRAINT host_org_binding_host_uuid_nonzero CHECK (
    host_org_id IS NULL OR host_org_id <> '00000000-0000-0000-0000-000000000000'::uuid
  )
);

ALTER TABLE work.host_org_binding ENABLE ROW LEVEL SECURITY;
ALTER TABLE work.host_org_binding FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON work.host_org_binding
  USING (work_org_id = current_setting('app.org_id', true))
  WITH CHECK (work_org_id = current_setting('app.org_id', true));

-- The governance snapshot, completeness verifier and duplicate-host guard
-- deliberately enumerate every tenant. They run as work_owner through narrowly
-- granted definers, while every workload role remains unable to read this table
-- directly. This SELECT-only owner policy grants no DML or workload-role access.
CREATE POLICY host_org_binding_owner_read ON work.host_org_binding
  FOR SELECT TO work_owner USING (true);

-- Restate 0006's provisioning contract at this head. In particular, keep the
-- policy_created audit payload unchanged: it is consumed evidence, not merely a
-- convenient place to add a new field.
CREATE OR REPLACE FUNCTION work.provision_org_defaults(
  p_org_id text,
  p_period_id text DEFAULT to_char(now(), 'YYYY-MM')
) RETURNS jsonb
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = work, pg_catalog
AS $$
DECLARE
  policy_rows int := 0;
  account_id uuid;
BEGIN
  IF p_org_id IS NULL OR p_org_id = '' THEN
    RAISE EXCEPTION 'invalid_request:org_id' USING ERRCODE = '22023';
  END IF;
  PERFORM set_config('app.org_id', p_org_id, true);
  IF NOT EXISTS (SELECT 1 FROM work.org WHERE id = p_org_id) THEN
    RAISE EXCEPTION 'org_not_found' USING ERRCODE = 'P0002';
  END IF;
  INSERT INTO work.org_policy (org_id) VALUES (p_org_id)
  ON CONFLICT (org_id) DO NOTHING;
  GET DIAGNOSTICS policy_rows = ROW_COUNT;
  account_id := work.ensure_quota_account(
    p_org_id, 'default', p_period_id, 1000000, 'soft');
  INSERT INTO work.host_org_binding
    (work_org_id, host_org_id, governance_scope, provenance)
  VALUES (p_org_id, NULL, 'unmapped', 'provisioned_unmapped')
  ON CONFLICT (work_org_id) DO NOTHING;
  IF policy_rows > 0 THEN
    PERFORM work.append_audit(
      p_org_id, NULL, 'org.provisioned', 'org', p_org_id,
      jsonb_build_object(
        'policy_created', true,
        'quota_account_id', account_id,
        'period_id', p_period_id,
        'limit_tokens', 1000000,
        'enforcement', 'soft'
      )
    );
  END IF;
  RETURN jsonb_build_object(
    'policy_created', policy_rows > 0,
    'quota_account_id', account_id,
    'period_id', p_period_id
  );
END;
$$;

-- The backfill is the only cross-tenant write in this increment. Keep the
-- exception scoped to this transactional migration instead of leaving a broad
-- owner-read policy on work.org that every SECURITY DEFINER function could use.
ALTER TABLE work.org NO FORCE ROW LEVEL SECURITY;
ALTER TABLE work.host_org_binding NO FORCE ROW LEVEL SECURITY;
INSERT INTO work.host_org_binding
  (work_org_id, host_org_id, governance_scope, provenance)
SELECT id, NULL, 'unmapped', 'migration_0103_unclassified'
FROM work.org
ON CONFLICT (work_org_id) DO NOTHING;
ALTER TABLE work.host_org_binding FORCE ROW LEVEL SECURITY;
ALTER TABLE work.org FORCE ROW LEVEL SECURITY;

CREATE FUNCTION work.governance_host_bindings()
RETURNS TABLE(work_org_id text, host_org_id uuid, governance_scope text,
              provenance text, revision bigint)
LANGUAGE sql
SECURITY DEFINER
SET search_path = work, pg_catalog
STABLE
AS $$
  SELECT work_org_id, host_org_id, governance_scope, provenance, revision
  FROM work.host_org_binding
  ORDER BY work_org_id
$$;

CREATE FUNCTION work.lock_governance_host_binding(
  p_work_org_id text,
  p_expected_revision bigint
) RETURNS bigint
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = work, pg_catalog
AS $$
DECLARE
  v_revision bigint;
BEGIN
  IF p_work_org_id IS NULL OR btrim(p_work_org_id) = '' THEN
    RAISE EXCEPTION 'invalid_request:work_org_id' USING ERRCODE = '22023';
  END IF;
  IF p_expected_revision IS NULL OR p_expected_revision < 1 THEN
    RAISE EXCEPTION 'invalid_request:expected_revision' USING ERRCODE = '22023';
  END IF;
  IF current_setting('app.org_id', true) IS DISTINCT FROM p_work_org_id THEN
    RAISE EXCEPTION 'insufficient_privilege' USING ERRCODE = '42501';
  END IF;
  SELECT revision INTO v_revision FROM work.host_org_binding
  WHERE work_org_id = p_work_org_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'host_org_binding_not_found' USING ERRCODE = 'P0002';
  END IF;
  IF v_revision IS DISTINCT FROM p_expected_revision THEN
    RAISE EXCEPTION 'governance_revision_conflict' USING ERRCODE = 'P0001',
      DETAIL = v_revision::text;
  END IF;
  RETURN v_revision;
END;
$$;

CREATE FUNCTION work.bind_host_org(
  p_work_org_id text,
  p_host_org_id uuid,
  p_provenance text,
  p_expected_revision bigint
) RETURNS jsonb
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = work, pg_catalog
AS $$
DECLARE
  binding work.host_org_binding%ROWTYPE;
  cursor_row work.governance_event_cursor%ROWTYPE;
  v_revision bigint;
  v_previous_context text := current_setting('app.org_id', true);
BEGIN
  IF p_work_org_id IS NULL OR btrim(p_work_org_id) = '' THEN
    RAISE EXCEPTION 'invalid_request:work_org_id' USING ERRCODE = '22023';
  END IF;
  IF p_host_org_id IS NULL
     OR p_host_org_id = '00000000-0000-0000-0000-000000000000'::uuid THEN
    RAISE EXCEPTION 'invalid_request:host_org_id' USING ERRCODE = '22023';
  END IF;
  IF p_provenance IS NULL OR btrim(p_provenance) = ''
     OR octet_length(p_provenance) > 512 THEN
    RAISE EXCEPTION 'invalid_request:provenance' USING ERRCODE = '22023';
  END IF;
  IF p_expected_revision IS NULL OR p_expected_revision < 1 THEN
    RAISE EXCEPTION 'invalid_request:expected_revision' USING ERRCODE = '22023';
  END IF;
  PERFORM set_config('app.org_id', p_work_org_id, true);
  IF NOT EXISTS (SELECT 1 FROM work.org WHERE id = p_work_org_id) THEN
    RAISE EXCEPTION 'org_not_found' USING ERRCODE = 'P0002';
  END IF;

  SELECT * INTO binding FROM work.host_org_binding
  WHERE work_org_id = p_work_org_id FOR UPDATE;
  IF FOUND AND binding.revision IS DISTINCT FROM p_expected_revision THEN
    RAISE EXCEPTION 'governance_revision_conflict' USING ERRCODE = 'P0001',
      DETAIL = binding.revision::text;
  END IF;
  IF NOT FOUND AND p_expected_revision <> 1 THEN
    RAISE EXCEPTION 'host_org_binding_not_found' USING ERRCODE = 'P0002';
  END IF;
  SELECT * INTO cursor_row FROM work.governance_event_cursor
  WHERE org_id = p_work_org_id FOR UPDATE;
  IF FOUND THEN
    RAISE EXCEPTION 'host_org_binding_locked_by_governance_cursor' USING ERRCODE = 'P0001';
  END IF;
  IF EXISTS (SELECT 1 FROM work.host_org_binding
             WHERE host_org_id = p_host_org_id AND work_org_id <> p_work_org_id) THEN
    RAISE EXCEPTION 'host_org_already_bound' USING ERRCODE = '23505';
  END IF;

  v_revision := COALESCE(binding.revision, 0) + 1;
  INSERT INTO work.host_org_binding
    (work_org_id, host_org_id, governance_scope, provenance, revision, updated_at)
  VALUES
    (p_work_org_id, p_host_org_id, 'mapped', p_provenance, v_revision, now())
  ON CONFLICT (work_org_id) DO UPDATE SET
    host_org_id = EXCLUDED.host_org_id,
    governance_scope = EXCLUDED.governance_scope,
    provenance = EXCLUDED.provenance,
    revision = EXCLUDED.revision,
    updated_at = now();

  PERFORM set_config('app.org_id', v_previous_context, true);
  RETURN jsonb_build_object(
    'work_org_id', p_work_org_id,
    'host_org_id', p_host_org_id,
    'governance_scope', 'mapped',
    'provenance', p_provenance,
    'revision', v_revision
  );
END;
$$;

CREATE FUNCTION work.mark_host_org_unmapped(
  p_work_org_id text,
  p_provenance text,
  p_expected_revision bigint
) RETURNS jsonb
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = work, pg_catalog
AS $$
DECLARE
  binding work.host_org_binding%ROWTYPE;
  cursor_row work.governance_event_cursor%ROWTYPE;
  v_revision bigint;
  v_previous_context text := current_setting('app.org_id', true);
BEGIN
  IF p_work_org_id IS NULL OR btrim(p_work_org_id) = '' THEN
    RAISE EXCEPTION 'invalid_request:work_org_id' USING ERRCODE = '22023';
  END IF;
  IF p_provenance IS NULL OR btrim(p_provenance) = ''
     OR octet_length(p_provenance) > 512 THEN
    RAISE EXCEPTION 'invalid_request:provenance' USING ERRCODE = '22023';
  END IF;
  IF p_expected_revision IS NULL OR p_expected_revision < 1 THEN
    RAISE EXCEPTION 'invalid_request:expected_revision' USING ERRCODE = '22023';
  END IF;
  PERFORM set_config('app.org_id', p_work_org_id, true);
  IF NOT EXISTS (SELECT 1 FROM work.org WHERE id = p_work_org_id) THEN
    RAISE EXCEPTION 'org_not_found' USING ERRCODE = 'P0002';
  END IF;

  SELECT * INTO binding FROM work.host_org_binding
  WHERE work_org_id = p_work_org_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'host_org_binding_not_found' USING ERRCODE = 'P0002';
  END IF;
  IF binding.revision IS DISTINCT FROM p_expected_revision THEN
    RAISE EXCEPTION 'governance_revision_conflict' USING ERRCODE = 'P0001',
      DETAIL = binding.revision::text;
  END IF;
  SELECT * INTO cursor_row FROM work.governance_event_cursor
  WHERE org_id = p_work_org_id FOR UPDATE;
  IF FOUND THEN
    RAISE EXCEPTION 'host_org_binding_locked_by_governance_cursor' USING ERRCODE = 'P0001';
  END IF;

  v_revision := binding.revision + 1;
  UPDATE work.host_org_binding
  SET host_org_id = NULL, governance_scope = 'unmapped',
      provenance = p_provenance, revision = v_revision, updated_at = now()
  WHERE work_org_id = p_work_org_id;

  PERFORM set_config('app.org_id', v_previous_context, true);
  RETURN jsonb_build_object(
    'work_org_id', p_work_org_id,
    'host_org_id', NULL,
    'governance_scope', 'unmapped',
    'provenance', p_provenance,
    'revision', v_revision
  );
END;
$$;

CREATE FUNCTION work.verify_host_org_bindings(
  p_expected_org_ids text[]
) RETURNS jsonb
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = work, pg_catalog
STABLE
AS $$
DECLARE
  v_org_count bigint;
  v_binding_count bigint;
  v_mapped_count bigint;
  v_unmapped_count bigint;
  v_duplicate_host_count bigint;
  v_missing_binding_count bigint;
  v_invalid_shape_count bigint;
  v_extra_binding_count bigint := 0;
  v_duplicate_expected_count bigint := 0;
  v_invalid_expected_count bigint := 0;
  v_expected_distinct_count bigint;
BEGIN
  IF p_expected_org_ids IS NULL THEN
    RAISE EXCEPTION 'invalid_request:expected_org_ids' USING ERRCODE = '22023';
  END IF;
  SELECT count(*), count(*) FILTER (WHERE governance_scope = 'mapped'),
         count(*) FILTER (WHERE governance_scope = 'unmapped')
  INTO v_binding_count, v_mapped_count, v_unmapped_count
  FROM work.host_org_binding;
  SELECT count(*) INTO v_duplicate_host_count FROM (
    SELECT host_org_id FROM work.host_org_binding
    WHERE host_org_id IS NOT NULL GROUP BY host_org_id HAVING count(*) > 1
  ) duplicates;
  SELECT count(*) INTO v_invalid_shape_count
  FROM work.host_org_binding
  WHERE (governance_scope = 'mapped' AND host_org_id IS NULL)
     OR host_org_id = '00000000-0000-0000-0000-000000000000'::uuid
     OR (governance_scope = 'unmapped' AND host_org_id IS NOT NULL)
     OR governance_scope NOT IN ('mapped', 'unmapped')
     OR provenance IS NULL OR btrim(provenance) = ''
     OR octet_length(provenance) > 512 OR revision < 1;

  SELECT count(*), count(DISTINCT expected_org_id)
  INTO v_org_count, v_expected_distinct_count
  FROM unnest(p_expected_org_ids) AS expected(expected_org_id);
  v_duplicate_expected_count := v_org_count - v_expected_distinct_count;
  SELECT count(*) INTO v_invalid_expected_count
  FROM unnest(p_expected_org_ids) AS expected(expected_org_id)
  WHERE expected_org_id IS NULL OR btrim(expected_org_id) = ''
     OR octet_length(expected_org_id) > 128;
  SELECT count(*) INTO v_missing_binding_count
  FROM unnest(p_expected_org_ids) AS expected(expected_org_id)
  WHERE NOT EXISTS (
    SELECT 1 FROM work.host_org_binding b
    WHERE b.work_org_id = expected.expected_org_id
  );
  SELECT count(*) INTO v_extra_binding_count
  FROM work.host_org_binding b
  WHERE NOT (b.work_org_id = ANY (p_expected_org_ids));

  RETURN jsonb_build_object(
    'complete', v_org_count = v_binding_count AND v_duplicate_host_count = 0
      AND v_missing_binding_count = 0 AND v_invalid_shape_count = 0
      AND v_extra_binding_count = 0 AND v_duplicate_expected_count = 0
      AND v_invalid_expected_count = 0
      AND v_mapped_count + v_unmapped_count = v_binding_count,
    'org_count', v_org_count,
    'binding_count', v_binding_count,
    'mapped_count', v_mapped_count,
    'unmapped_count', v_unmapped_count,
    'duplicate_host_count', v_duplicate_host_count,
    'missing_binding_count', v_missing_binding_count,
    'invalid_shape_count', v_invalid_shape_count,
    'extra_binding_count', v_extra_binding_count,
    'duplicate_expected_org_count', v_duplicate_expected_count,
    'invalid_expected_org_count', v_invalid_expected_count
  );
END;
$$;

REVOKE ALL ON TABLE work.host_org_binding FROM PUBLIC;
REVOKE ALL ON TABLE work.host_org_binding FROM work_api, work_worker,
  work_directory, work_ledger, work_governance_events, work_operator, work_ops;
REVOKE ALL ON FUNCTION work.provision_org_defaults(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.governance_host_bindings() FROM PUBLIC;
REVOKE ALL ON FUNCTION work.lock_governance_host_binding(text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.bind_host_org(text, uuid, text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.mark_host_org_unmapped(text, text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION work.verify_host_org_bindings(text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION work.provision_org_defaults(text, text) TO work_worker;
GRANT EXECUTE ON FUNCTION work.governance_host_bindings() TO work_governance_events, work_ops;
GRANT EXECUTE ON FUNCTION work.lock_governance_host_binding(text, bigint) TO work_governance_events;
GRANT EXECUTE ON FUNCTION work.bind_host_org(text, uuid, text, bigint) TO work_ops;
GRANT EXECUTE ON FUNCTION work.mark_host_org_unmapped(text, text, bigint) TO work_ops;
GRANT EXECUTE ON FUNCTION work.verify_host_org_bindings(text[])
  TO work_governance_events, work_ops;

RESET ROLE;
