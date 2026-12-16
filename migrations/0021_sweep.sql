-- idp-host schema v21 (ADR-0001 D245-D252): the sweeper of the runs that wait, and the sealed columns of a run that has ended.
--
-- (1) runs.wait_until is when a run that waits for its owner's decision is next due for the sweeper: the earliest expiry of its pending
-- confirmations, written when the run starts to wait and cleared when it stops. The worker's role cannot read tool_calls across tenants, so the time
-- is on the run. NULL means "due now": a run that was waiting before this column existed is judged by the sweeper's own transaction for it, which
-- reads the calls and the deadline under the run's row lock (D35 holds as it did).
-- (2) the partial indexes the sweeper selects by: runs waiting for a decision, by wait_until; and runs that are not over, by deadline.
-- (3) what runs that have already ended still held is cleared, and wait_until is backfilled, tenant by tenant: the row-level security of runs
-- applies to its owner too (FORCE), so each tenant is bound first, as migration 17 does; and each statement names the tenant (as 17 does), because a
-- superuser (how compose applies the migrations) is not held by the policy, and without the filter every pass would rewrite every tenant's rows.
--
-- There is NO constraint here. The constraint "an ended run holds none of the sealed columns" (migration 22) is added once no binary that does not
-- clear them is running (RUNBOOK); this release's integration tests apply it to every scratch database to show that the code complies.
ALTER TABLE runs ADD COLUMN wait_until timestamptz;

CREATE INDEX runs_wait_sweep ON runs (wait_until) WHERE status = 'AWAITING_INPUT';
CREATE INDEX runs_deadline_sweep ON runs (deadline_at) WHERE status IN ('QUEUED', 'RUNNING', 'AWAITING_INPUT', 'AWAITING_SUBAGENT');

DO $$
DECLARE
  t uuid;
BEGIN
  FOR t IN SELECT id FROM tenants LOOP
    PERFORM set_config('app.tenant_id', t::text, true);
    UPDATE runs r SET wait_until = (
      SELECT min(c.confirmation_expires_at) FROM tool_calls c
      WHERE c.tenant_id = r.tenant_id AND c.run_id = r.id AND c.state = 'PENDING_CONFIRMATION')
    WHERE r.status = 'AWAITING_INPUT' AND r.tenant_id = t;
    UPDATE runs SET credential = NULL, credential_expires_at = NULL, credential_refresh = NULL, credential_ref = NULL, credential_renewing_until = NULL,
      credential_renew_token = NULL, cmi_credential = NULL, cmi_credential_ref = NULL, cmi_renewing_until = NULL, cmi_renew_token = NULL, file_tickets = NULL
    WHERE tenant_id = t AND status IN ('COMPLETED', 'FAILED', 'CANCELED')
      AND (credential IS NOT NULL OR credential_expires_at IS NOT NULL OR credential_refresh IS NOT NULL OR credential_ref IS NOT NULL
        OR credential_renewing_until IS NOT NULL OR credential_renew_token IS NOT NULL OR cmi_credential IS NOT NULL OR cmi_credential_ref IS NOT NULL
        OR cmi_renewing_until IS NOT NULL OR cmi_renew_token IS NOT NULL OR file_tickets IS NOT NULL);
  END LOOP;
END $$;
