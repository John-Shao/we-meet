-- 0099: task deletion must include every content-reference kind created by model execution.
-- Inputs and artifact versions were shredded before, but model requests, canonical state,
-- receipts and rejection evidence survived the task tombstone.
SET ROLE work_owner;

CREATE OR REPLACE FUNCTION work.delete_task_core(
  p_org_id text,
  p_task_id uuid,
  p_actor_subject_id text,
  p_required_owner text,
  p_expected_revision bigint,
  p_reason text,
  p_action text
) RETURNS int
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = work, pg_catalog
AS $$
DECLARE
  task_row work.task%ROWTYPE;
  refs jsonb;
  artifact_count int;
BEGIN
  SELECT * INTO task_row
  FROM work.task t
  WHERE t.id = p_task_id AND t.org_id = p_org_id
  FOR UPDATE;
  IF NOT FOUND
     OR (p_required_owner IS NOT NULL AND task_row.owner_subject_id <> p_required_owner) THEN
    RAISE EXCEPTION 'task_not_found' USING ERRCODE = 'P0002';
  END IF;
  IF task_row.deleted_at IS NOT NULL THEN
    RETURN 0;
  END IF;
  IF p_expected_revision IS NOT NULL AND task_row.revision <> p_expected_revision THEN
    RAISE EXCEPTION 'version_conflict' USING ERRCODE = 'P0001', DETAIL = task_row.revision::text;
  END IF;
  IF task_row.active_run_id IS NOT NULL OR work.task_has_blocking_operation(p_task_id, p_org_id) THEN
    RAISE EXCEPTION 'run_not_quiescent' USING ERRCODE = 'P0001';
  END IF;

  SELECT COALESCE(jsonb_agg(DISTINCT s.ref), '[]'::jsonb) INTO refs
  FROM (
    SELECT v.content_ref AS ref
    FROM work.artifact a
    JOIN work.artifact_version v ON v.artifact_id = a.id AND v.org_id = a.org_id
    WHERE a.task_id = p_task_id AND a.org_id = p_org_id
    UNION
    SELECT i.content_ref
    FROM work.input_object i
    WHERE i.id = task_row.input_id AND i.org_id = p_org_id AND i.task_id = p_task_id
    UNION
    SELECT cr.content_ref
    FROM work.content_reference cr
    WHERE cr.task_id = p_task_id AND cr.org_id = p_org_id
  ) s
  WHERE NOT EXISTS (
    SELECT 1 FROM work.input_object i2
    WHERE i2.org_id = p_org_id AND i2.content_ref = s.ref AND i2.deleted_at IS NULL
      AND i2.task_id IS DISTINCT FROM p_task_id
  )
  AND NOT EXISTS (
    SELECT 1 FROM work.artifact_version v2
    JOIN work.artifact a2 ON a2.id = v2.artifact_id AND a2.org_id = v2.org_id
    WHERE v2.org_id = p_org_id AND v2.content_ref = s.ref AND a2.deleted_at IS NULL
      AND a2.task_id <> p_task_id
  )
  AND NOT EXISTS (
    SELECT 1 FROM work.content_reference cr2
    WHERE cr2.org_id = p_org_id AND cr2.content_ref = s.ref
      AND cr2.tombstoned_at IS NULL AND cr2.task_id IS DISTINCT FROM p_task_id
  );

  INSERT INTO work.artifact_tombstone (artifact_id, org_id)
  SELECT a.id, a.org_id FROM work.artifact a
  WHERE a.task_id = p_task_id AND a.org_id = p_org_id AND a.deleted_at IS NULL
  ON CONFLICT (artifact_id) DO NOTHING;
  UPDATE work.artifact a
  SET state = 'deleted', deleted_at = now(), updated_at = now()
  WHERE a.task_id = p_task_id AND a.org_id = p_org_id AND a.deleted_at IS NULL;
  GET DIAGNOSTICS artifact_count = ROW_COUNT;

  UPDATE work.input_object i
  SET status = 'deleted', deleted_at = now()
  WHERE i.id = task_row.input_id AND i.org_id = p_org_id AND i.task_id = p_task_id
    AND i.deleted_at IS NULL;

  UPDATE work.content_reference cr
  SET tombstoned_at = now(), updated_at = now()
  WHERE cr.task_id = p_task_id AND cr.org_id = p_org_id AND cr.tombstoned_at IS NULL;

  UPDATE work.submission_dedup d
  SET task_deleted = true
  WHERE d.org_id = p_org_id AND d.task_id = p_task_id;

  UPDATE work.task t
  SET deleted_at = now(), title = '[deleted]', revision = t.revision + 1, updated_at = now()
  WHERE t.id = p_task_id AND t.org_id = p_org_id;

  INSERT INTO work.outbox (org_id, aggregate_type, aggregate_id, event_id, payload)
  VALUES (p_org_id, 'content', p_task_id, gen_random_uuid(),
          jsonb_build_object('kind', 'content_shred', 'task_id', p_task_id, 'content_refs', refs));

  PERFORM work.append_audit(
    p_org_id, p_actor_subject_id, p_action, 'task', p_task_id::text,
    jsonb_build_object('reason', p_reason, 'artifacts', artifact_count,
                       'content_refs', jsonb_array_length(refs), 'owner_subject_id', task_row.owner_subject_id)
  );
  RETURN jsonb_array_length(refs);
END;
$$;

RESET ROLE;
