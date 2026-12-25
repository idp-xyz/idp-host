-- idp-host schema v25 (ADR-0001 D429, which D260 put off): the database refuses a sealed column on a run that has ended.
--
-- Every path of the program that ends a run has cleared the eleven sealed columns in the same statement since schema v21 (D247). The constraint was left out there because a program from
-- before it clears five of them only, and would fail to end a run. It can come now: v21 was released on 2026-12-16, with several releases after it, and the integration tests have run every
-- path under this constraint since then.
--
-- No program from before v21 may be running when this is applied: it could not end its runs (RUNBOOK). None can be started after it: the startup check compares the versions.
--
-- (1) what such a program left on runs that have ended is cleared once more, tenant by tenant and with the tenant named in the statement, for the reasons 0021 gives, and only where there is
-- something to clear. (2) the constraint, checked against every row: runs is locked for that one scan.
DO $$
DECLARE
  t uuid;
BEGIN
  FOR t IN SELECT id FROM tenants LOOP
    PERFORM set_config('app.tenant_id', t::text, true);
    UPDATE runs SET credential = NULL, credential_expires_at = NULL, credential_refresh = NULL, credential_ref = NULL, credential_renewing_until = NULL,
      credential_renew_token = NULL, cmi_credential = NULL, cmi_credential_ref = NULL, cmi_renewing_until = NULL, cmi_renew_token = NULL, file_tickets = NULL
    WHERE tenant_id = t AND status IN ('COMPLETED', 'FAILED', 'CANCELED')
      AND (credential IS NOT NULL OR credential_expires_at IS NOT NULL OR credential_refresh IS NOT NULL OR credential_ref IS NOT NULL
        OR credential_renewing_until IS NOT NULL OR credential_renew_token IS NOT NULL OR cmi_credential IS NOT NULL OR cmi_credential_ref IS NOT NULL
        OR cmi_renewing_until IS NOT NULL OR cmi_renew_token IS NOT NULL OR file_tickets IS NOT NULL);
  END LOOP;
END $$;

ALTER TABLE runs ADD CONSTRAINT runs_terminal_purged CHECK (status NOT IN ('COMPLETED', 'FAILED', 'CANCELED') OR (
  credential IS NULL AND credential_expires_at IS NULL AND credential_refresh IS NULL AND credential_ref IS NULL AND credential_renewing_until IS NULL AND
  credential_renew_token IS NULL AND cmi_credential IS NULL AND cmi_credential_ref IS NULL AND cmi_renewing_until IS NULL AND cmi_renew_token IS NULL AND file_tickets IS NULL));
