-- idp-host schema v24 (ADR-0001 D410-D412; platform docs/adr/host-steering-delegation-design.md 2): a ceiling over the tokens of a whole tree of runs.
--
-- tenant_policies.max_tokens_per_tree is the tenant's ceiling over what a run and every sub-agent run below it use together; a release's
-- limits.maxTokensPerTree overrides it for the runs that are the root of their tree. 0 = unlimited, which is what every tenant has after this migration.
--
-- runs.closing_step is the step a run that has delegated got to write its answer in when the ceiling was reached (D412): NULL until then, and written once,
-- with the step. A worker that takes the run again reads here that the run has had it.
--
-- What a tree used is not stored: it is the sum of runs.tokens_used below the root, found with the index runs_children (0004). A counter on the root would
-- make sub-agents that run side by side wait for each other.
ALTER TABLE tenant_policies ADD COLUMN max_tokens_per_tree bigint NOT NULL DEFAULT 0 CHECK (max_tokens_per_tree >= 0);
ALTER TABLE runs ADD COLUMN closing_step int CHECK (closing_step >= 1);
