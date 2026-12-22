-- idp-host schema v22 (ADR-0001 D313-D319; platform docs/adr/surface-refresh-design.md 2.3): what the last refresh of a surface returned.
--
-- One row per run whose surface its owner has refreshed (run ids are unique per tenant, so the key has both), overwritten by each refresh: attempt
-- numbers the refreshes (the newest one is the only one that may write its result), in_flight_until says that one is being made (it runs out by itself
-- when the process dies), member_set holds the values the member set by data-model path, snapshot is the ACTIVITY_SNAPSHOT and bound its report. The row
-- holds business data and lives as long as the run: the purge of a deletion and of an erasure removes it, and the erasure's scan reads it (it is not
-- a declared record, and no column of it is left out). refreshed_at is NULL until a refresh has succeeded.
--
-- The service role cannot delete a row, the erasure role can do nothing but read and delete.
CREATE TABLE surface_refreshes (
  tenant_id       uuid NOT NULL REFERENCES tenants(id),
  run_id          text NOT NULL,
  owner           text NOT NULL,
  attempt         bigint NOT NULL,
  in_flight_until timestamptz,
  member_set      jsonb NOT NULL DEFAULT '{}'::jsonb,
  snapshot        jsonb,
  bound           jsonb,
  refreshed_at    timestamptz,
  PRIMARY KEY (tenant_id, run_id),
  FOREIGN KEY (tenant_id, run_id) REFERENCES runs (tenant_id, id),
  CHECK ((refreshed_at IS NULL) = (snapshot IS NULL) AND (refreshed_at IS NULL) = (bound IS NULL))
);
-- the refreshes of one member that are in flight are counted before another one starts
CREATE INDEX surface_refreshes_in_flight ON surface_refreshes (tenant_id, owner) WHERE in_flight_until IS NOT NULL;

ALTER TABLE surface_refreshes ENABLE ROW LEVEL SECURITY;
ALTER TABLE surface_refreshes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_rows ON surface_refreshes USING (tenant_id = current_tenant()) WITH CHECK (tenant_id = current_tenant());

GRANT SELECT, INSERT, UPDATE ON surface_refreshes TO idp_host_app;
GRANT SELECT, DELETE ON surface_refreshes TO idp_host_eraser;
