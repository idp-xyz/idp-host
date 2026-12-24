-- idp-host schema v23 (ADR-0001 D400-D406; platform docs/adr/host-steering-delegation-design.md 1.3): what a member said to a run while it was in progress.
--
-- One row per message (run ids are unique per tenant, so the key has both), numbered by seq in the order they were taken in, under the lock of the run's row.
-- id is the HOST's and becomes the id of the thread message. A message waits until delivered_at says that the step delivered_step was given it; what was
-- delivered is on the thread, so content is emptied in the same statement, and a repeat of the request (the same idempotency_key) is told from another
-- message by content_sha256. A row that still waits when its run has ended was not delivered: nothing writes that down, it is read so (D404). The row holds
-- what the member wrote and lives as long as the run: the purge of a deletion and of an erasure removes it, and the erasure's scan reads it (it is not a
-- declared record, and no column of it is left out).
--
-- The service role cannot delete a row, the erasure role can do nothing but read and delete.
CREATE TABLE run_messages (
  tenant_id       uuid NOT NULL REFERENCES tenants(id),
  run_id          text NOT NULL,
  seq             integer NOT NULL,
  id              text NOT NULL,
  content         text,
  content_sha256  text NOT NULL,
  idempotency_key text NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  delivered_at    timestamptz,
  delivered_step  integer,
  PRIMARY KEY (tenant_id, run_id, seq),
  UNIQUE (tenant_id, run_id, idempotency_key),
  UNIQUE (tenant_id, id),
  FOREIGN KEY (tenant_id, run_id) REFERENCES runs (tenant_id, id),
  CHECK ((delivered_at IS NULL) = (content IS NOT NULL) AND (delivered_at IS NULL) = (delivered_step IS NULL))
);

ALTER TABLE run_messages ENABLE ROW LEVEL SECURITY;
ALTER TABLE run_messages FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON run_messages USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());

GRANT SELECT, INSERT, UPDATE ON run_messages TO idp_host_app;
GRANT SELECT, DELETE ON run_messages TO idp_host_eraser;
