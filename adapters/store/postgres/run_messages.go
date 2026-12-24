package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// What a member says to a run while it is in progress (ADR-0001 D400-D404): taken in under the lock of the run's row, given to the next step in the
// transaction that starts it.

// memberStarted says that a member themself started the run r: it is no sub-agent's, no flow's, no evaluation's and no A2A client's. It is the only place this is written: the
// data-flow rule asks it of the user messages of a thread (D355), and a message is taken in and given to a run only where it holds (D401), so that whatever is delivered was
// written by a member.
const memberStarted = `r.parent_run_id IS NULL AND r.execution_ref IS NULL AND r.purpose IS NULL AND NOT starts_with(r.idempotency_key, '` + run.A2AKeyPrefix + `')`

// The refusals of a message that depend on the run (D400), all of them 409.
const (
	codeRunEnded        = "RUN_ENDED"
	codeRunEnding       = "RUN_ENDING"
	codeMessageNotTaken = "MESSAGE_NOT_TAKEN"
	codeMessageLimit    = "MESSAGE_LIMIT"
)

// NewRunMessage is a member's message to a run.
type NewRunMessage struct {
	RunID          string
	Owner          string // the member who sends it: the run has to be theirs
	IdempotencyKey string
	Content        string
	// MaxSteps is how many steps the harness makes of a run of the release (model.StepLimit): whether one is still to come depends on it.
	MaxSteps func(def agent.Definition) int
}

func (in NewRunMessage) validate() error {
	switch {
	case in.IdempotencyKey == "" || !utf8.ValidString(in.IdempotencyKey) || utf8.RuneCountInString(in.IdempotencyKey) > 128:
		return fail("INVALID", "Idempotency-Key is required (at most 128 characters)")
	case !utf8.ValidString(in.Content) || strings.ContainsRune(in.Content, 0):
		return fail("INVALID", "content must be UTF-8 text without U+0000")
	case strings.TrimSpace(in.Content) == "":
		return fail("INVALID", "content is required")
	case utf8.RuneCountInString(in.Content) > run.MaxMessageCharacters:
		return fail("INVALID", "content has more than %d characters", run.MaxMessageCharacters)
	}
	return nil
}

// AddRunMessage takes a message in, or answers for the one that was taken in under its key before (replayed). The run's row is locked first, so a message and the end of the
// run are in one order (D403): what is taken in here is seen by Finish, and a run that has ended takes nothing.
func (s *Store) AddRunMessage(ctx context.Context, tenant string, in NewRunMessage) (out *run.RunMessage, replayed bool, err error) {
	if err := in.validate(); err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256([]byte(in.Content))
	hash := hex.EncodeToString(sum[:])
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		out, replayed = nil, false
		// the member's own run and nobody else's (an administrator's neither): one and the same answer for a run that is not there
		r, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND owner = $2 FOR UPDATE`, in.RunID, in.Owner))
		if err != nil {
			return err
		}
		if err := s.hook("message:locked", r.ID); err != nil {
			return err
		}
		// a repeat is answered before the state of the run is looked at: it says what became of the message
		if out, err = messageOf(ctx, tx, r, in.IdempotencyKey, hash); err != nil || out != nil {
			replayed = out != nil
			return err
		}
		if err := s.takesMessages(ctx, tx, r, in.MaxSteps); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM run_messages WHERE run_id = $1`, r.ID).Scan(&n); err != nil {
			return err
		}
		if n >= run.MaxMessages {
			return fail(codeMessageLimit, "the run has taken %d messages, which is all it takes", run.MaxMessages)
		}
		out = &run.RunMessage{MessageID: model.NewMessageID(), RunID: r.ID, State: run.MessageWaiting}
		if err := tx.QueryRow(ctx, `INSERT INTO run_messages (tenant_id, run_id, seq, id, content, content_sha256, idempotency_key) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING created_at`,
			tenant, r.ID, n+1, out.MessageID, in.Content, hash, in.IdempotencyKey).Scan(&out.CreatedAt); err != nil {
			return err
		}
		out.CreatedAt = out.CreatedAt.UTC()
		return appendEvents(ctx, tx, tenant, r.ID, []agui.Event{agui.Custom(agui.CustomMessageReceived, map[string]any{"messageId": out.MessageID, "content": in.Content, "createdAt": out.CreatedAt})})
	})
	if err != nil {
		return nil, false, err
	}
	return out, replayed, nil
}

// messageOf is the message the run r took in under the key, nil when it has none; another content under the key is a conflict.
func messageOf(ctx context.Context, tx pgx.Tx, r *run.Run, key, hash string) (*run.RunMessage, error) {
	m := &run.RunMessage{RunID: r.ID, State: run.MessageWaiting}
	var had string
	var at *time.Time
	switch err := tx.QueryRow(ctx, `SELECT id, content_sha256, created_at, delivered_at, coalesce(delivered_step, 0) FROM run_messages WHERE run_id = $1 AND idempotency_key = $2`, r.ID, key).
		Scan(&m.MessageID, &had, &m.CreatedAt, &at, &m.Step); {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	case had != hash:
		return nil, fail("CONFLICT", "Idempotency-Key was used for another message")
	}
	switch {
	case at != nil:
		m.State = run.MessageDelivered
	case run.Terminal(r.Status):
		m.State = run.MessageUndelivered
	}
	m.CreatedAt = m.CreatedAt.UTC()
	return m, nil
}

// takesMessages says why the locked run r takes no message, if it does not: it is over, it is of a kind that takes none (D402), or no step of it is to come.
func (s *Store) takesMessages(ctx context.Context, tx pgx.Tx, r *run.Run, maxSteps func(agent.Definition) int) error {
	if run.Terminal(r.Status) {
		return fail(codeRunEnded, "the run has ended")
	}
	var member bool
	if err := tx.QueryRow(ctx, `SELECT `+memberStarted+` FROM runs r WHERE r.id = $1`, r.ID).Scan(&member); err != nil {
		return err
	}
	switch {
	case r.ParentRunID != "":
		return fail(codeMessageNotTaken, "this is a sub-agent run, which takes no messages: send them to the run that started it")
	case r.Purpose != "":
		return fail(codeMessageNotTaken, "this is an evaluation run, which takes no messages")
	case r.ExecutionRef != "":
		return fail(codeMessageNotTaken, "a flow started this run (executionRef): it takes no messages")
	case !member:
		return fail(codeMessageNotTaken, "an A2A client started this run: it takes no messages")
	case r.Input.ToolExecution == run.ToolExecutionCaller:
		return fail(codeMessageNotTaken, "the caller executes the tools of this run (toolExecution caller): it takes no messages")
	}
	env, err := envelopeOf(ctx, tx, r.ReleaseID)
	if se := new(Error); err != nil && !errors.As(err, &se) {
		return err
	}
	var doc *agent.Document
	if err == nil {
		doc, err = agent.Open(env)
	}
	if err != nil {
		return fail(codeRunEnding, "the run's release cannot be loaded") // and the next worker that takes the run fails it
	}
	if doc.Definition.Output != nil {
		return fail(codeMessageNotTaken, "the agent answers once, with structured output: its runs take no messages")
	}
	now, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	switch {
	case r.CancelRequested:
		return fail(codeRunEnding, "the run is being cancelled")
	case run.Overdue(r.DeadlineAt, now):
		return fail(codeRunEnding, "the run's time is up")
	case r.ClosingStep > 0: // D412
		return fail(codeRunEnding, "the run is writing its last answer: the token budget of the whole task is used up")
	case r.StepCount >= maxSteps(doc.Effective()):
		return fail(codeRunEnding, "the run is at its last step")
	}
	return nil
}

// deliverMessages gives the step that starts the messages that wait for the run r (D401): they go to the thread in their order, and what the row keeps is what a repeat of the
// request is answered from.
func deliverMessages(ctx context.Context, tx pgx.Tx, c *run.Claim, r *run.Run, step int) ([]agui.Message, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, m.content FROM run_messages m JOIN runs r ON r.tenant_id = m.tenant_id AND r.id = m.run_id
		WHERE m.run_id = $1 AND m.delivered_at IS NULL AND `+memberStarted+` ORDER BY m.seq`, c.RunID)
	if err != nil {
		return nil, err
	}
	msgs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agui.Message, error) {
		m := agui.Message{Role: agui.RoleUser, Kind: agui.KindInterjection}
		return m, row.Scan(&m.ID, &m.Content)
	})
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	if _, err := appendMessages(ctx, tx, c.TenantID, r.ThreadID, c.RunID, msgs); err != nil {
		return nil, err
	}
	ids, events := make([]string, len(msgs)), make([]agui.Event, len(msgs))
	for i, m := range msgs {
		ids[i], events[i] = m.ID, agui.Custom(agui.CustomMessageDelivered, map[string]any{"messageId": m.ID, "step": step})
	}
	if _, err := tx.Exec(ctx, `UPDATE run_messages SET delivered_at = now(), delivered_step = $2, content = NULL WHERE run_id = $1 AND id = ANY($3)`, c.RunID, step, ids); err != nil {
		return nil, err
	}
	return msgs, appendEvents(ctx, tx, c.TenantID, c.RunID, events)
}

// messagesWait reports whether messages of the member wait for a run that is not being cancelled.
const messagesWait = `SELECT NOT r.cancel_requested AND EXISTS (SELECT 1 FROM run_messages m WHERE m.tenant_id = r.tenant_id AND m.run_id = r.id AND m.delivered_at IS NULL) FROM runs r WHERE r.id = $1`

// MessagesWaiting is a look, without the lock, at whether messages wait for the claimed run (D403): the harness asks before it does anything of a run's end. A message that comes
// after the look is found by FinishUnlessWaiting.
func (s *Store) MessagesWaiting(ctx context.Context, c *run.Claim) (waiting bool, err error) {
	err = s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, messagesWait, c.RunID).Scan(&waiting)
		if errors.Is(err, pgx.ErrNoRows) {
			return run.ErrFenced // erased (H6)
		}
		return err
	})
	return waiting, err
}

// attachUndelivered fills UndeliveredMessages of the runs that have ended, with one query (D404).
func attachUndelivered(ctx context.Context, tx pgx.Tx, runs ...*run.Run) error {
	var ids []string
	byID := map[string]*run.Run{}
	for _, r := range runs {
		if run.Terminal(r.Status) {
			ids = append(ids, r.ID)
			byID[r.ID] = r
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT run_id, id, content, created_at FROM run_messages WHERE run_id = ANY($1) AND delivered_at IS NULL ORDER BY run_id, seq`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var m run.UndeliveredMessage
		if err := rows.Scan(&id, &m.MessageID, &m.Content, &m.CreatedAt); err != nil {
			return err
		}
		m.CreatedAt = m.CreatedAt.UTC()
		byID[id].UndeliveredMessages = append(byID[id].UndeliveredMessages, m)
	}
	return rows.Err()
}
