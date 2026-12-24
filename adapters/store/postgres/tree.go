package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agui"
	"idp-host/internal/run"
)

// The ceiling over a whole tree of runs in the store (ADR-0001 D410-D412): a run and every sub-agent run below it.

// treeTokensSQL goes from a run up to the root of its tree, takes the ceiling of the root's release (the tenant's, $3, where the release sets none) and sums what every run
// below the root has used. The sum is not made for a tree without a ceiling. A sub-agent run claims its own agent's release, so the root's is read where it is stored.
const treeTokensSQL = `WITH RECURSIVE up AS (
		SELECT id, parent_run_id, release_id FROM runs WHERE tenant_id = $1 AND id = $2
		UNION ALL
		SELECT p.id, p.parent_run_id, p.release_id FROM up JOIN runs p ON p.tenant_id = $1 AND p.id = up.parent_run_id
	), root AS (
		SELECT up.id, coalesce(nullif((l.document::json #>> '{definition,limits,maxTokensPerTree}')::bigint, 0), $3) AS cap
		FROM up JOIN agent_releases l ON l.id = up.release_id WHERE up.parent_run_id IS NULL
	), tree AS (
		SELECT r.id, r.tokens_used FROM root JOIN runs r ON r.tenant_id = $1 AND r.id = root.id
		UNION ALL
		SELECT c.id, c.tokens_used FROM tree JOIN runs c ON c.tenant_id = $1 AND c.parent_run_id = tree.id
	) SELECT cap, CASE WHEN cap > 0 THEN (SELECT sum(tokens_used)::bigint FROM tree) ELSE 0 END FROM root`

// treeTokens is the ceiling over the run's tree (0 = none) and what the tree has used (D410, D411). own is the ceiling of the run's own release: a run that is the root, with
// none there and none in the policy, costs no query. Nothing is locked and no counter is kept on the root, so sub-agents that run side by side never wait for each other;
// the price is a soft ceiling: each of them may be one step over. What a remote A2A agent uses is not known and not counted.
func treeTokens(ctx context.Context, tx pgx.Tx, r *run.Run, own int64, p Policy) (limit, used int64, err error) {
	if r.ParentRunID == "" && own == 0 && p.MaxTokensPerTree == 0 {
		return 0, 0, nil
	}
	err = tx.QueryRow(ctx, treeTokensSQL, r.TenantID, r.ID, p.MaxTokensPerTree).Scan(&limit, &used)
	return limit, used, err
}

// closes decides about a step at the ceiling of the tree (D412): under it the step is one like any other; a run that has delegated gets the step as its closing one, in which it
// writes its answer; a run that never has fails as at any other budget. That the run delegated is read from its events: a sub-agent run was created, or a remote agent sent
// the task (a delegation that was refused writes neither).
func closes(ctx context.Context, tx pgx.Tx, r *run.Run, own int64, p Policy) (bool, error) {
	limit, used, err := treeTokens(ctx, tx, r, own, p)
	if err != nil || limit == 0 || used < limit {
		return false, err
	}
	var delegated bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_events WHERE run_id = $1 AND type = $2 AND payload->>'name' = $3)`, r.ID, agui.EventCustom, agui.CustomSubagentStarted).Scan(&delegated); err != nil {
		return false, err
	}
	if !delegated {
		return false, &run.Failure{Code: run.FailBudget, Message: run.TreeSpentMessage}
	}
	return true, nil
}

// closeAgain is a run that a worker left in its closing step (runs.closing_step says so). When the answer is on the thread there is nothing left to do but to end the run:
// it is the last message there, so an answer of an earlier step that the run went on from for a message of the member (D403) is not taken for it.
// Otherwise the same step is taken again, in its own row: its number, and with it the limit of steps, stays what it was, and STEP_STARTED, which is in the stream, is not written
// again. The row is open again and keeps what an attempt that ended had used (stepUsage adds to it).
func closeAgain(ctx context.Context, tx pgx.Tx, c *run.Claim, r *run.Run, provider, model string) (answered bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT message->>'role' = 'assistant' AND coalesce(message->>'content', '') <> '' AND coalesce(message->'toolCalls', '[]'::jsonb) = '[]'::jsonb
		FROM thread_messages WHERE thread_id = $1 ORDER BY seq DESC LIMIT 1), false)`, r.ThreadID).Scan(&answered); err != nil || answered {
		return answered, err
	}
	_, err = tx.Exec(ctx, `UPDATE run_steps SET provider = $3, model = $4, worker = $5, finished_at = NULL WHERE run_id = $1 AND step = $2`, r.ID, r.ClosingStep, provider, model, c.WorkerID)
	return false, err
}

// TreeSpent reports whether the ceiling over the claimed run's tree is reached, so that nothing new is delegated (D412). own is the ceiling of the run's own release.
func (s *Store) TreeSpent(ctx context.Context, c *run.Claim, own int64) (spent bool, err error) {
	err = s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		policy, err := policyOf(ctx, tx, c.TenantID)
		if err != nil {
			return err
		}
		limit, used, err := treeTokens(ctx, tx, r, own, policy)
		spent = limit > 0 && used >= limit
		return err
	})
	return spent, err
}
