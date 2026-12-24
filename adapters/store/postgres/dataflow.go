package postgres

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
)

// The data-flow rule in the store (ADR-0001 D347-D356): what a run starts with is written with it (runs.input.internalData), and what it did since is read from its rows.

// startsWith says why a new run counts from its start as one that has read internal data, or run.InternalNone (D349). The first reason that holds is the one that is kept.
// fresh are the messages the thread takes from the request; threadRead what threadReadInternal said.
func startsWith(in CreateRunInput, doc *agent.Document, fresh []agui.Message, threadRead bool) string {
	switch {
	case len(in.Input.Attachments) > 0 || in.FilesWithheld || len(in.Past.Images) > 0:
		return run.InternalAttachments
	case slices.ContainsFunc(in.Input.Context, func(c agui.Context) bool { return c.Description != run.ContextAction }):
		return run.InternalContext // the caller's business data, an entry of the CMI, or the note that says some were withheld
	case in.ContextPackageID != "" && doc.Definition.Context.OnStale == "refresh":
		return run.InternalRefresh // even an empty package: what a refresh brings is in one worker's memory, and the next claim reads the input of the creation
	case in.ExecutionRef != "":
		return run.InternalExecution
	case strings.HasPrefix(in.IdempotencyKey, run.A2AKeyPrefix):
		return run.InternalPeer
	case slices.ContainsFunc(fresh, func(m agui.Message) bool { return m.Role != agui.RoleUser }):
		return run.InternalMessages
	case threadRead:
		return run.InternalThread
	}
	return run.InternalNone
}

// threadReadInternal reports whether an earlier run of the thread was created marked (or by a version that stored nothing), or sent an internal call. The calls of a run are
// judged by the patterns of the gateway its own release uses; a gateway without patterns has no public results.
func threadReadInternal(ctx context.Context, tx pgx.Tx, threadID string, publicResult map[string][]string) (bool, error) {
	var marked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE thread_id = $1 AND input->>'internalData' IS DISTINCT FROM $2)`, threadID, run.InternalNone).Scan(&marked); err != nil || marked {
		return marked, err
	}
	rows, err := tx.Query(ctx, `WITH sent AS MATERIALIZED (
			SELECT DISTINCT r.release_id, c.tool, c.state = $3 AS frontend FROM tool_calls c JOIN runs r ON r.tenant_id = c.tenant_id AND r.id = c.run_id
			WHERE r.thread_id = $1 AND c.state = ANY($2)),
		gateways AS MATERIALIZED (
			SELECT id, document::json #>> '{definition,tools,gateway}' AS gateway FROM agent_releases WHERE id IN (SELECT release_id FROM sent))
		SELECT sent.tool, sent.frontend, coalesce(gateways.gateway, '') FROM sent LEFT JOIN gateways ON gateways.id = sent.release_id`, threadID, run.SentStates, run.CallFrontend)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var tool, gateway string
		var frontend bool
		if err := rows.Scan(&tool, &frontend, &gateway); err != nil {
			return false, err
		}
		if run.InternalCall(publicResult[gateway], tool, frontend) {
			marked = true
		}
	}
	return marked, rows.Err()
}

// DataFlow reads what the harness needs to make the mark of a claimed run again (D350): the tools it sent a call of. A claim loads only the calls that are not finished, so
// they are read here. With addresses it also says which user messages of the thread a member wrote (D355) and how many confirmations the run has asked for, once marked, for
// addresses that only the model or an internal result had (D356): the events of the run are the record of what was asked and why.
func (s *Store) DataFlow(ctx context.Context, c *run.Claim, addresses bool) (*run.DataFlow, error) {
	out := &run.DataFlow{}
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT tool, state = $3 FROM tool_calls WHERE run_id = $1 AND state = ANY($2)`, c.RunID, run.SentStates, run.CallFrontend)
		if err != nil {
			return err
		}
		if out.Sent, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (sent run.SentCall, err error) {
			return sent, row.Scan(&sent.Tool, &sent.Frontend)
		}); err != nil || !addresses {
			return err
		}
		if rows, err = tx.Query(ctx, `SELECT m.id FROM thread_messages m JOIN runs r ON r.tenant_id = m.tenant_id AND r.id = m.run_id
			WHERE m.thread_id = $1 AND m.message->>'role' = 'user' AND r.parent_run_id IS NULL AND r.execution_ref IS NULL AND r.purpose IS NULL AND NOT starts_with(r.idempotency_key, $2)`,
			r.ThreadID, run.A2AKeyPrefix); err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		out.MemberMessages = make(map[string]bool, len(ids))
		for _, id := range ids {
			out.MemberMessages[id] = true
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM run_events WHERE run_id = $1 AND type = $2 AND payload->>'name' = $3 AND payload->'value'->>'internalDataRead' = 'true'
			AND payload->'value'->>'addressOrigin' = ANY($4)`, c.RunID, agui.EventCustom, agui.CustomConfirmationRequired, []string{run.AddressAgent, run.AddressInternal}).Scan(&out.Asked)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
