-- idp-host schema v20: provider state kept to be given back (ADR-0001 D174).
--
-- The reasoning a provider returned for an assistant message (DeepSeek's reasoning_content) must be sent back to it unchanged. It is kept apart
-- from the message: its own column, sealed with a key of the tenant (AES-GCM, tenant, thread and message bound as additional data), read by the
-- run loader only. Deleting a conversation or erasing a subject deletes the rows, so the column goes with them. state_endpoint (provider kind and
-- host: no secret) and state_bytes (the plain size, for the per-thread cap) let the operator purge by endpoint and let the cap be read without
-- opening anything.
ALTER TABLE thread_messages ADD COLUMN provider_state bytea;
ALTER TABLE thread_messages ADD COLUMN state_endpoint text;
ALTER TABLE thread_messages ADD COLUMN state_bytes integer NOT NULL DEFAULT 0;
-- the thread has been told once that its reasoning cannot be given back (idp.host/reasoning.unavailable)
ALTER TABLE threads ADD COLUMN reasoning_gap_noted boolean NOT NULL DEFAULT false;
-- the tenant may turn the replay off ("off"); empty is on where the provider declares it
ALTER TABLE tenant_policies ADD COLUMN reasoning_replay text NOT NULL DEFAULT '';
