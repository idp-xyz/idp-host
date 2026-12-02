-- idp-host schema v18: conversation deletion and subject erasure (ADR-0001 D102-D107; docs/adr/h6-erasure-design.md).
--
-- (1) Tombstones. A deleted or erased thread and its runs stay as rows (the ids are burnt for ever: a create, replay or resume that names
-- one is a 410; run_steps, the usage tombstone, still reference the runs) with everything personal cleared. erased_at marks them; erased_by
-- is the id of the deletion or erasure that made them; purged_at says the content of a thread has been deleted. The columns the run kept
-- for the member's own request (input, idempotency_key and the digest of the request) lose their NOT NULL: a tombstone has none of them.
-- (2) The service role cannot see a tombstone: RESTRICTIVE policies on runs and threads add "erased_at IS NULL" to every statement it runs,
-- so the ~49 queries of the store need no change, a worker's claim never finds an erased run, and the service role cannot set or clear the
-- mark (the policy's check applies to the new row too). Only the erasure role writes it. The views below are how the service role learns that
-- an id is burnt (410 against 404) and nothing more: they run as the schema owner, which the restrictive policy (TO idp_host_app) does not
-- bind, and they filter by the transaction's tenant themselves.
-- (3) The erasure role: the purge deletes what the service role must never delete (events, audit rows are append-only for it).
-- (4) The deletion and erasure records, and the outbox that tells the CMI (and the authorization server) what to redact or revoke, retried
-- until it is done.

-- run_steps.worker: the worker that started the step. A model call that ends after its conversation was deleted records its tokens and timings on
-- its own step row, matched by run, step and worker (the usage tombstone cannot be dodged by deleting while a call is in flight).
ALTER TABLE run_steps ADD COLUMN worker text;
-- usage_estimated: a call cut short (the owner's cancel, the deletion of its conversation) reports no usage; the step records the completion tokens
-- counted from what was streamed and the prompt tokens as the harness estimates them, and says so.
ALTER TABLE run_steps ADD COLUMN usage_estimated boolean NOT NULL DEFAULT false;

DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'idp_host_eraser') THEN
    CREATE ROLE idp_host_eraser NOLOGIN NOBYPASSRLS;
  END IF;
END $$;

ALTER TABLE threads
  ADD COLUMN erased_at timestamptz,
  ADD COLUMN erased_kind text CHECK (erased_kind IN ('deleted', 'erased')),  -- deleted: by its member; erased: by a subject erasure
  ADD COLUMN erased_by uuid,
  ADD COLUMN purged_at timestamptz,
  ADD CONSTRAINT threads_erased_consistent CHECK ((erased_at IS NULL) = (erased_kind IS NULL));
ALTER TABLE runs
  ADD COLUMN erased_at timestamptz,
  ADD COLUMN erased_kind text CHECK (erased_kind IN ('deleted', 'erased')),
  ADD COLUMN erased_by uuid,
  ADD CONSTRAINT runs_erased_consistent CHECK ((erased_at IS NULL) = (erased_kind IS NULL));
ALTER TABLE runs ALTER COLUMN input DROP NOT NULL;
ALTER TABLE runs ALTER COLUMN idempotency_key DROP NOT NULL;
ALTER TABLE runs ALTER COLUMN request_sha256 DROP NOT NULL;
CREATE INDEX threads_erased_by ON threads (tenant_id, erased_by) WHERE erased_by IS NOT NULL;
CREATE INDEX runs_erased_by ON runs (tenant_id, erased_by) WHERE erased_by IS NOT NULL;
CREATE INDEX threads_unpurged ON threads (tenant_id) WHERE erased_at IS NOT NULL AND purged_at IS NULL;

CREATE POLICY not_erased ON runs AS RESTRICTIVE FOR ALL TO idp_host_app USING (erased_at IS NULL);
CREATE POLICY not_erased ON threads AS RESTRICTIVE FOR ALL TO idp_host_app USING (erased_at IS NULL);

CREATE VIEW thread_tombstones AS
  SELECT tenant_id, id, erased_kind, CASE WHEN erased_kind = 'deleted' THEN owner END AS owner
  FROM threads WHERE erased_at IS NOT NULL AND tenant_id = current_tenant();
CREATE VIEW run_tombstones AS
  SELECT tenant_id, id, thread_id, erased_kind, CASE WHEN erased_kind = 'deleted' THEN owner END AS owner
  FROM runs WHERE erased_at IS NOT NULL AND tenant_id = current_tenant();
GRANT SELECT ON thread_tombstones, run_tombstones TO idp_host_app;

-- the records ---------------------------------------------------------------------------------------------------------------------------
-- A conversation deletion: who deleted (as an HMAC under the tenant's key) and whether the purge is done.
CREATE TABLE thread_deletions (
  id         uuid PRIMARY KEY,
  tenant_id  uuid NOT NULL REFERENCES tenants(id),
  thread_id  text NOT NULL,
  owner_hmac text,
  status     text NOT NULL CHECK (status IN ('purging', 'done')),
  lease_until timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  done_at    timestamptz
);
CREATE INDEX thread_deletions_open ON thread_deletions (created_at) WHERE status = 'purging';

-- A subject erasure, the record of the processing that is kept: the subject only as an HMAC under the tenant's key (subject_sealed holds the
-- subject itself, sealed, only until the erasure is verified: the steps after the approval need it, and it is cleared with the last one).
CREATE TABLE erasures (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL REFERENCES tenants(id),
  subject_hmac    text NOT NULL,
  subject_sealed  bytea,
  reason_digest   text NOT NULL,
  requested_by    text NOT NULL,
  approved_by     text,
  idempotency_key text NOT NULL,
  status          text NOT NULL CHECK (status IN ('awaiting_approval', 'pending', 'verified', 'failed')),
  domains         jsonb NOT NULL DEFAULT '{}'::jsonb,
  attempts        int NOT NULL DEFAULT 0,
  lease_until     timestamptz,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  approved_at     timestamptz,
  verified_at     timestamptz,
  CHECK (approved_by IS NULL OR approved_by <> requested_by)
);
-- one erasure per (tenant, subject): a request for a subject that has one in flight, or verified, returns it; a failed one can be requested again
CREATE UNIQUE INDEX erasures_one_per_subject ON erasures (tenant_id, subject_hmac) WHERE status IN ('awaiting_approval', 'pending', 'verified');
CREATE UNIQUE INDEX erasures_by_key ON erasures (tenant_id, idempotency_key);
CREATE INDEX erasures_open ON erasures (updated_at) WHERE status = 'pending';

-- What the CMI is to redact (kind cmi: package ids and "run:<id>" refs) and what the authorization server is to revoke (kind revoke: a sealed
-- refresh token), delivered by a background worker with retries. A delivered entry is scrubbed: the ids and the sealed token are removed and
-- done_at is set. An entry names ids only until it is delivered.
CREATE TABLE cmi_redaction_outbox (
  id          bigserial PRIMARY KEY,
  tenant_id   uuid NOT NULL REFERENCES tenants(id),
  kind        text NOT NULL CHECK (kind IN ('cmi', 'revoke')),
  source_kind text NOT NULL CHECK (source_kind IN ('deletion', 'erasure')),
  source_id   uuid NOT NULL,
  package_ids text[] NOT NULL DEFAULT '{}',
  run_refs    text[] NOT NULL DEFAULT '{}',
  subject     text,           -- cmi: the thread's owner or the erased subject, sent with the ids (one batch, one subject); scrubbed with them
  token_kind  text,           -- revoke: which authorization server ('gateway' or 'cmi')
  sealed      bytea,          -- revoke: the sealed refresh token (or, for the CMI credential, the sealed token document)
  not_before  timestamptz NOT NULL DEFAULT now(),
  attempts    int NOT NULL DEFAULT 0,
  lease_until timestamptz,
  done_at     timestamptz,
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX cmi_redaction_outbox_due ON cmi_redaction_outbox (not_before) WHERE done_at IS NULL;
CREATE INDEX cmi_redaction_outbox_source ON cmi_redaction_outbox (tenant_id, source_id);

DO $$ DECLARE t text; BEGIN
  FOREACH t IN ARRAY ARRAY['thread_deletions', 'erasures', 'cmi_redaction_outbox'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    EXECUTE format('CREATE POLICY tenant_rows ON %I USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant())', t);
    -- the background sweep reads across tenants to find work, as the claim of runs does (it binds the tenant before touching anything else)
    EXECUTE format('CREATE POLICY eraser_sweep ON %I USING (current_setting(''app.role'', true) = ''eraser'') WITH CHECK (current_setting(''app.role'', true) = ''eraser'')', t);
  END LOOP;
END $$;

-- the erasure role --------------------------------------------------------------------------------------------------------------------
-- (only what it reads: the usage rows for the scan, the release of a run for the gateway that issued its credential, the schema version)
GRANT SELECT ON run_steps, agent_releases, schema_migrations TO idp_host_eraser;
GRANT SELECT, UPDATE ON threads, runs TO idp_host_eraser;
GRANT SELECT, DELETE ON thread_messages, run_events, run_sources, citation_counters, citation_known, sessions TO idp_host_eraser;
GRANT SELECT, UPDATE, DELETE ON tool_calls TO idp_host_eraser;
GRANT SELECT, INSERT, UPDATE ON audit_events TO idp_host_eraser;  -- the erasure's own records, and the scrub of free text (section 9)
GRANT SELECT, UPDATE ON evaluations TO idp_host_eraser;
GRANT SELECT, INSERT, UPDATE ON thread_deletions, erasures, cmi_redaction_outbox TO idp_host_eraser;
GRANT USAGE ON SEQUENCE audit_events_id_seq, cmi_redaction_outbox_id_seq TO idp_host_eraser;
