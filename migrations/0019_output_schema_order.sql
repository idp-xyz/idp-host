-- idp-host schema v19: structured output (ADR-0001 D127-D135).
--
-- The draft of an agent keeps the output schema as it was written: a provider generates the fields of a structured answer in the order the
-- schema lists them, and jsonb rewrites the order of an object's keys (shortest key first). The column becomes json, which keeps the text.
-- The text of every draft written until now was produced from jsonb, so nothing changes for them.
ALTER TABLE agents ALTER COLUMN definition TYPE json USING definition::text::json;
