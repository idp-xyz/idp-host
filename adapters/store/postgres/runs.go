package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/canonical"
	"idp-host/internal/cmiclient"
	"idp-host/internal/credential"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// CreateRunInput is a run request as the API normalized it.
type CreateRunInput struct {
	ThreadID       string
	RunID          string // optional, caller-chosen
	AgentRef       string // id or name
	Owner          string
	IdempotencyKey string
	Messages       []agui.Message // the conversation as sent; messages already on the thread are skipped
	Input          run.Input
	Credential     *credential.Token // delegated gateway token, sealed before storage
	FileTickets    *run.FileTickets  // the member's file tickets (D37), sealed before storage
	EarlierRefs    []string          // the earlier images the caller offered, by reference (D339): part of the request, so of its digest
	Past           run.Past          // what the conversation's runs say of them: stored with the run, never part of the request's digest
	RawHash        string            // digest of the request as sent (see FindReplayRaw); stored for the early replay check
	RewriteUsage   *RewriteUsage     // the model call that rewrote the question (D66), counted as the run's step 0
	CMICredential  *credential.Token // the member's CMI credential for the knowledge tools (D68), sealed before storage
	// CitationNext is the number the run tree's counter starts at (D70): one past the knowledge items the first package numbered, 1 when
	// it numbered none. Sources are the records of those items. The run is the root of its tree.
	CitationNext  int
	CitationFirst int // the number the thread's counter was at when the package was numbered; the run is refused if it moved (D70)
	Sources       []run.Source
	TraceID       string
	Traceparent   string // the W3C traceparent of the request, for the worker's turn to continue (D57)
	ReleaseID     string // the approved release to run; "" = the agent's current release
	ExecutionRef  string // the caller's execution reference (EER), recorded on the run
	// D32: the CMI package the run's context came from, and the events that record how it was
	// resolved (or why it was skipped), appended right after RUN_STARTED
	ContextPackageID string
	Extra            []agui.Event
	// D349: what the store does not see in the rest of the request and needs to say whether the run starts as one that has read internal data: that files of the request were
	// withheld from it (D43), and the patterns of the tools whose results are public, by gateway, to judge the calls of the thread's earlier runs.
	FilesWithheld     bool
	PublicResultTools map[string][]string
}

const runCols = `tenant_id::text, id, thread_id, agent_id::text, release_id::text, release_digest, owner, status, idempotency_key, input, step_count, event_seq,
	fencing_epoch, coalesce(lease_owner, ''), lease_until, cancel_requested, coalesce(failure_code, ''), coalesce(failure_message, ''), coalesce(execution_ref, ''),
	credential_expires_at, coalesce(trace_id, ''), deadline_at, created_at, started_at, finished_at, coalesce(parent_run_id, ''), depth, coalesce(purpose, ''), coalesce(evaluation_id::text, ''), coalesce(context_package_id, ''), coalesce(traceparent, ''), coalesce(closing_step, 0)`

// activeStatuses are the statuses of a run that holds its thread and a place in the tenant's concurrency.
const activeStatuses = `('QUEUED', 'RUNNING', 'AWAITING_INPUT', 'AWAITING_SUBAGENT')`

// purgeSealed is the clause that clears everything a run holds sealed: the gateway credential and its refresh token, the reference to another run's
// credential and the renewal lease on it, the same for the member's CMI credential, and the file tickets (D247). It is one fragment, used by every
// path that ends a run (Finish, cancelResting, the sweeper, the erasure) and put in the same UPDATE that sets the end state: a constraint that says an
// ended run holds none of them is checked per statement.
const purgeSealed = `credential = NULL, credential_expires_at = NULL, credential_refresh = NULL, credential_ref = NULL, credential_renewing_until = NULL, credential_renew_token = NULL,
	cmi_credential = NULL, cmi_credential_ref = NULL, cmi_renewing_until = NULL, cmi_renew_token = NULL, file_tickets = NULL`

// SetTestHook sets a function the store calls at a few points of its transactions, with the point and the run: "sweep:locked" (the sweeper holds the
// run's row), "sweep:listed" (the sweeper is about to deal with a run it listed), "finish:locked", "decide:locked" and "message:locked" (Finish, the owner's decision and a member's message hold it). A test blocks in it to make a race happen in the order it
// wants, or returns an error (a deadlock, say) to see what the caller does with it. nil is no hook, which is how production runs.
func (s *Store) SetTestHook(fn func(point, runID string) error) {
	s.hookMu.Lock()
	s.testHook = fn
	s.hookMu.Unlock()
}

func (s *Store) hook(point, runID string) error {
	s.hookMu.Lock()
	fn := s.testHook
	s.hookMu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(point, runID)
}

func scanRun(row pgx.Row) (*run.Run, error) {
	var r run.Run
	var input []byte
	var leaseUntil, credExp, startedAt, finishedAt *time.Time
	if err := row.Scan(&r.TenantID, &r.ID, &r.ThreadID, &r.AgentID, &r.ReleaseID, &r.ReleaseDigest, &r.Owner, &r.Status, &r.IdempotencyKey, &input, &r.StepCount, &r.EventSeq,
		&r.FencingEpoch, &r.LeaseOwner, &leaseUntil, &r.CancelRequested, &r.FailureCode, &r.FailureMessage, &r.ExecutionRef,
		&credExp, &r.TraceID, &r.DeadlineAt, &r.CreatedAt, &startedAt, &finishedAt, &r.ParentRunID, &r.Depth, &r.Purpose, &r.EvaluationID, &r.ContextPackageID, &r.Traceparent, &r.ClosingStep); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fail("NOT_FOUND", "run not found")
		}
		return nil, err
	}
	if err := json.Unmarshal(input, &r.Input); err != nil {
		return nil, err
	}
	for dst, src := range map[*time.Time]*time.Time{&r.LeaseUntil: leaseUntil, &r.CredentialExpiresAt: credExp, &r.StartedAt: startedAt, &r.FinishedAt: finishedAt} {
		if src != nil {
			*dst = *src
		}
	}
	return &r, nil
}

func appendEvents(ctx context.Context, tx pgx.Tx, tenant, runID string, events []agui.Event) error {
	if len(events) == 0 {
		return nil
	}
	var seq int
	if err := tx.QueryRow(ctx, `UPDATE runs SET event_seq = event_seq + $3 WHERE tenant_id = $1 AND id = $2 RETURNING event_seq`, tenant, runID, len(events)).Scan(&seq); err != nil {
		return err
	}
	first := seq - len(events) + 1
	b := &pgx.Batch{}
	for i, e := range events {
		raw, err := json.Marshal(e)
		if err != nil {
			return err
		}
		b.Queue(`INSERT INTO run_events (tenant_id, run_id, seq, type, payload) VALUES ($1, $2, $3, $4, $5)`, tenant, runID, first+i, e.Type(), raw)
	}
	return tx.SendBatch(ctx, b).Close()
}

// CreateRun validates the request against the agent's current release, stores the new messages
// on the thread and queues the run. A repeated request (same thread, owner and idempotency key with
// the same content) returns the existing run.
func (s *Store) CreateRun(ctx context.Context, tenant string, in CreateRunInput) (*run.Run, bool, error) {
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 128 {
		return nil, false, fail("INVALID", "Idempotency-Key is required (at most 128 characters)")
	}
	if in.RunID != "" && !agui.ValidID(in.RunID) || in.ThreadID != "" && !agui.ValidID(in.ThreadID) {
		return nil, false, fail("INVALID", "runId and threadId must match ^[A-Za-z0-9_.:-]{1,128}$")
	}
	if (in.Credential != nil || in.FileTickets != nil) && s.Box == nil {
		return nil, false, errors.New("credential key not configured")
	}
	var out *run.Run
	replayed := false
	attempt := func() error {
		return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			a, err := getAgent(ctx, tx, in.AgentRef, false)
			if err != nil {
				return err
			}
			var releaseID string
			var env *agent.Envelope
			var doc *agent.Document
			if in.ReleaseID != "" { // a pinned release: it must be an approved release of this agent
				releaseID = in.ReleaseID
				var owner string
				if err := tx.QueryRow(ctx, `SELECT agent_id::text FROM agent_releases WHERE id = $1`, releaseID).Scan(&owner); err != nil || owner != a.ID {
					return fail("CONFLICT", "release %s is not a release of agent %s", releaseID, a.Name)
				}
				if env, err = envelopeOf(ctx, tx, releaseID); err != nil {
					return err
				}
				if doc, err = agent.Open(env); err != nil {
					return fail("GONE", "release %s is corrupt: %s", releaseID, err)
				}
			} else if releaseID, env, doc, err = currentRelease(ctx, tx, a); err != nil {
				return err
			}
			threadID := in.ThreadID
			if threadID == "" {
				threadID = "thr_" + strings.ReplaceAll(NewUUID(), "-", "")
			}
			th, err := scanThread(tx.QueryRow(ctx, `SELECT `+threadCols+` FROM threads WHERE id = $1 FOR UPDATE`, threadID))
			if err != nil {
				var se *Error
				if !errors.As(err, &se) || se.Code != "NOT_FOUND" {
					return err
				}
				if err := threadGone(ctx, tx, threadID, in.Owner, "FORBIDDEN"); err != nil { // H6: an id that was deleted is burnt
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO threads (tenant_id, id, owner, agent_id) VALUES ($1, $2, $3, $4)`, tenant, threadID, in.Owner, a.ID); err != nil {
					if isUniqueViolation(err) {
						return errRetry // a concurrent request created the thread; the retry locks it
					}
					return err
				}
				th = &Thread{ID: threadID, Owner: in.Owner, AgentID: &a.ID}
			}
			if th.Owner != in.Owner {
				return fail("FORBIDDEN", "thread belongs to another user")
			}
			if th.AgentID != nil && *th.AgentID != a.ID {
				return fail("CONFLICT", "thread is bound to another agent")
			}
			if th.AgentID == nil {
				if _, err := tx.Exec(ctx, `UPDATE threads SET agent_id = $2 WHERE id = $1`, threadID, a.ID); err != nil {
					return err
				}
			}
			hash, err := requestHash(a.ID, in)
			if err != nil {
				return err
			}
			existing, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE thread_id = $1 AND owner = $2 AND idempotency_key = $3`, threadID, in.Owner, in.IdempotencyKey))
			if err == nil {
				var stored string
				if err := tx.QueryRow(ctx, `SELECT request_sha256 FROM runs WHERE id = $1`, existing.ID).Scan(&stored); err != nil {
					return err
				}
				if stored != hash {
					return fail("CONFLICT", "Idempotency-Key was used for a different request")
				}
				out, replayed = existing, true
				return attachSources(ctx, tx, out)
			} else if se := new(Error); !errors.As(err, &se) {
				return err
			}
			runID := in.RunID
			if runID == "" {
				runID = "run_" + strings.ReplaceAll(NewUUID(), "-", "")
			}
			// a run on this thread that is still in flight must finish first: one turn at a time
			var active int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE thread_id = $1 AND status IN `+activeStatuses, threadID).Scan(&active); err != nil {
				return err
			}
			if active > 0 {
				return fail("CONFLICT", "a run is still in progress on this thread")
			}
			// D349: what the thread's earlier runs did decides how this one starts; read under the thread's lock (no run of it can begin or end meanwhile) and before the turn
			// of the tenant's creations, which the reading does not need
			threadRead, err := threadReadInternal(ctx, tx, threadID, in.PublicResultTools)
			if err != nil {
				return err
			}
			// governance (D15, D320): concurrency, the tenant's and the owner's, and the daily token budget
			policy, err := policyOf(ctx, tx, tenant)
			if err != nil {
				return err
			}
			if err := s.checkQuota(ctx, tx, tenant, in.Owner, policy, true); err != nil {
				return err
			}
			// AG-UI callers send the whole conversation each run: messages already on the thread are
			// skipped by id, and - for clients that re-label what the HOST produced - an assistant
			// message repeating a known tool call, or a tool message answering an already answered
			// call, is skipped too.
			history, err := threadMessages(ctx, tx, threadID)
			if err != nil {
				return err
			}
			known, knownCalls, knownResults := map[string]bool{}, map[string]bool{}, map[string]bool{}
			for _, m := range history {
				known[m.ID] = true
				for _, c := range m.ToolCalls {
					knownCalls[c.ID] = true
				}
				if m.Role == agui.RoleTool {
					knownResults[m.ToolCallID] = true
				}
			}
			// D174 (review S7): a client that re-labels what the HOST wrote (a new id on an answer it was sent) must not turn it into a message of
			// the caller's: the HOST's own copy has the provider's reasoning, the new one never would. A text answer of the HOST is matched by what
			// it says, once each.
			hostSaid := map[string]int{}
			if rows, err := tx.Query(ctx, `SELECT message->>'content' FROM thread_messages WHERE thread_id = $1 AND run_id IS NOT NULL AND message->>'role' = 'assistant'
				AND jsonb_array_length(coalesce(message->'toolCalls', '[]'::jsonb)) = 0 AND coalesce(message->>'content', '') <> ''`, threadID); err != nil {
				return err
			} else {
				for rows.Next() {
					var said string
					if err := rows.Scan(&said); err != nil {
						rows.Close()
						return err
					}
					hostSaid[said]++
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			}
			var fresh []agui.Message
			for _, m := range in.Messages {
				if known[m.ID] || (m.Role == agui.RoleTool && knownResults[m.ToolCallID]) {
					if known[m.ID] && m.Role == agui.RoleAssistant && len(m.ToolCalls) == 0 && hostSaid[m.Content] > 0 {
						hostSaid[m.Content]-- // the echo of the HOST's own message with its own id uses that message up
					}
					continue
				}
				if m.Role == agui.RoleAssistant && len(m.ToolCalls) == 0 && m.Content != "" && hostSaid[m.Content] > 0 {
					hostSaid[m.Content]--
					continue
				}
				if strings.HasPrefix(m.ID, "act_") { // D140: the id of an activity is the HOST's; echoed history (known above) is not refused
					return fail("INVALID", "message ids starting with act_ are the HOST's")
				}
				if strings.HasPrefix(m.ID, "eii_") { // D308: the id of a surface's activity event is the HOST's
					return fail("INVALID", "message ids starting with eii_ are the HOST's")
				}
				dup := false
				for _, c := range m.ToolCalls {
					if knownCalls[c.ID] {
						dup = true
					}
				}
				if dup {
					continue
				}
				fresh = append(fresh, m)
			}
			if len(fresh) == 0 && len(known) == 0 {
				return fail("INVALID", "the run needs at least one message")
			}
			var cred, credRefresh []byte
			var credExp any
			if in.Credential != nil {
				if cred, err = s.Box.Seal([]byte(in.Credential.AccessToken)); err != nil {
					return err
				}
				credExp = in.Credential.ExpiresAt
				if in.Credential.RefreshToken != "" { // D38: renewed within the user's session
					if credRefresh, err = s.Box.Seal([]byte(in.Credential.RefreshToken)); err != nil {
						return err
					}
				}
			}
			var cmiCred []byte
			if in.CMICredential != nil {
				if cmiCred, err = sealToken(s.Box, in.CMICredential); err != nil {
					return err
				}
			}
			var tickets []byte
			if in.FileTickets != nil {
				plain, _ := json.Marshal(in.FileTickets)
				if tickets, err = s.Box.Seal(plain); err != nil {
					return err
				}
			}
			input := in.Input // (a copy: the idempotency hash above was taken of the request without the image message)
			_, fresh = attachImages(runID, &input, fresh)
			input.EarlierImages, input.EarlierPlaces = in.Past.Images, in.Past.Places
			input.InternalData = startsWith(in, doc, fresh, threadRead) // D349: after the digest too, or a request sent again would conflict with itself
			inputRaw, _ := json.Marshal(input)
			dbNow, err := s.clock(ctx, tx) // D267: the deadline is the database's clock plus the limit: it is what the sweeper judges by
			if err != nil {
				return err
			}
			deadline := dbNow.Add(time.Duration(doc.Definition.Limits.RunTimeoutSeconds) * time.Second)
			var trace, execRef, ctxPkg, traceparent any
			if in.TraceID != "" {
				trace = in.TraceID
			}
			if in.Traceparent != "" {
				traceparent = in.Traceparent
			}
			if in.ExecutionRef != "" {
				execRef = in.ExecutionRef
			}
			if in.ContextPackageID != "" {
				ctxPkg = in.ContextPackageID
			}
			if _, err := tx.Exec(ctx, `INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input,
			credential, credential_expires_at, trace_id, deadline_at, execution_ref, context_package_id, file_tickets, credential_refresh, traceparent, cmi_credential, request_raw_sha256, tokens_used) VALUES ($1, $2, $3, $4, $5, $6, $7, 'QUEUED', $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, nullif($21, ''), $22)`,
				tenant, runID, threadID, a.ID, releaseID, env.Digest, in.Owner, in.IdempotencyKey, hash, inputRaw, cred, credExp, trace, deadline, execRef, ctxPkg, tickets, credRefresh, traceparent, cmiCred, in.RawHash, rewriteTokens(in.RewriteUsage)); err != nil {
				if isUniqueViolation(err) {
					if strings.Contains(constraintOf(err), "idempotency") {
						return errRetry // the same request raced; the retry replays it
					}
					return fail("CONFLICT", "run %s exists", runID)
				}
				return err
			}
			if in.CitationNext > 0 { // D70: the first package was numbered: the thread's counter moves past its numbers
				next, knownCount, err := lockCounter(ctx, tx, tenant, threadID)
				if err != nil {
					return err
				}
				if next != max(in.CitationFirst, 1) {
					return fail("CONFLICT", "the thread's citation numbers moved while the request was handled; send it again")
				}
				th := &threadTree{ctx: ctx, tx: tx, tenant: tenant, thread: threadID, found: map[string]bool{}}
				remembered, err := th.remember(in.Sources, knownCount)
				if err != nil {
					return err
				}
				if err := moveCounter(ctx, tx, tenant, threadID, in.CitationNext, remembered); err != nil {
					return err
				}
				if len(in.Sources) > 0 {
					if err := saveSources(ctx, tx, tenant, runID, &run.SourceSet{Items: in.Sources}); err != nil {
						return err
					}
				}
			}
			if u := in.RewriteUsage; u != nil {
				// D66: the question rewrite was a model call made for this run before it existed; its tokens are the run's, as step 0, so
				// that the tenant's daily budget (D15) counts them
				if _, err := tx.Exec(ctx, `INSERT INTO run_steps (tenant_id, run_id, step, provider, model, prompt_tokens, completion_tokens, latency_ms, stop_reason, finished_at)
					VALUES ($1, $2, 0, $3, $4, $5, $6, $7, 'rewrite', now())`, tenant, runID, u.Provider, u.Model, u.PromptTokens, u.CompletionTokens, u.LatencyMs); err != nil {
					return err
				}
			}
			if _, err := appendMessages(ctx, tx, tenant, threadID, runID, fresh); err != nil {
				return err
			}
			if err := appendEvents(ctx, tx, tenant, runID, append([]agui.Event{agui.RunStarted(threadID, runID)}, in.Extra...)); err != nil {
				return err
			}
			out, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1`, runID))
			return err
		})
	}
	var err error
	for i := 0; i < 3; i++ {
		if err = attempt(); !errors.Is(err, errRetry) {
			break
		}
	}
	return out, replayed, err
}

// GetRun returns a run of owner ("" = any owner).
func (s *Store) GetRun(ctx context.Context, tenant, owner, id string) (*run.Run, error) {
	var out *run.Run
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		if out, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND ($2 = '' OR owner = $2)`, id, owner)); err != nil {
			return err
		}
		if err := attachUndelivered(ctx, tx, out); err != nil {
			return err
		}
		return attachSources(ctx, tx, out)
	})
	return out, err
}

// ListRuns returns the runs of a thread, oldest first.
func (s *Store) ListRuns(ctx context.Context, tenant, owner, threadID string) ([]run.Run, error) {
	out := []run.Run{}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+runCols+` FROM runs WHERE thread_id = $1 AND ($2 = '' OR owner = $2) ORDER BY created_at LIMIT 500`, threadID, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRun(rows)
			if err != nil {
				return err
			}
			out = append(out, *r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		ptrs := make([]*run.Run, len(out))
		for i := range out {
			ptrs[i] = &out[i]
		}
		if err := attachUndelivered(ctx, tx, ptrs...); err != nil {
			return err
		}
		return attachSources(ctx, tx, ptrs...)
	})
	return out, err
}

// Events returns a run's events after the given event id (0 = from the start), at most limit.
func (s *Store) Events(ctx context.Context, tenant, owner, runID string, afterID int64, limit int) ([]run.Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	out := []run.Event{}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if _, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND ($2 = '' OR owner = $2)`, runID, owner)); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, seq, type, payload, at FROM run_events WHERE run_id = $1 AND id > $2 ORDER BY id LIMIT $3`, runID, afterID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e run.Event
			var raw []byte
			if err := rows.Scan(&e.ID, &e.Seq, &e.Type, &raw, &e.At); err != nil {
				return err
			}
			e.RunID = runID
			if err := json.Unmarshal(raw, &e.Payload); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

const callCols = `run_id, id, step, message_id, tool, arguments, arguments_sha256, state, confirmation_expires_at, coalesce(decided_by, ''), decided_at, coalesce(result, ''), is_error, created_at, finished_at, coalesce(child_run_id, '')`

func scanCall(row pgx.Row) (*run.ToolCall, error) {
	var c run.ToolCall
	var exp, decided, finished *time.Time
	if err := row.Scan(&c.RunID, &c.ID, &c.Step, &c.MessageID, &c.Tool, &c.Arguments, &c.ArgumentsSHA256, &c.State, &exp, &c.DecidedBy, &decided, &c.Result, &c.IsError, &c.CreatedAt, &finished, &c.ChildRunID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fail("NOT_FOUND", "tool call not found")
		}
		return nil, err
	}
	for dst, src := range map[*time.Time]*time.Time{&c.ConfirmationExpiresAt: exp, &c.DecidedAt: decided, &c.FinishedAt: finished} {
		if src != nil {
			*dst = *src
		}
	}
	return &c, nil
}

func runCalls(ctx context.Context, tx pgx.Tx, runID string, states []string, unresolvedOnly bool) ([]run.ToolCall, error) {
	q := `SELECT ` + callCols + ` FROM tool_calls WHERE run_id = $1`
	args := []any{runID}
	if len(states) > 0 {
		q += ` AND state = ANY($2)`
		args = append(args, states)
	}
	if unresolvedOnly {
		q += ` AND finished_at IS NULL`
	}
	rows, err := tx.Query(ctx, q+` ORDER BY step, created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []run.ToolCall{}
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ToolCalls returns a run's tool calls.
func (s *Store) ToolCalls(ctx context.Context, tenant, owner, runID string) ([]run.ToolCall, error) {
	var out []run.ToolCall
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if _, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND ($2 = '' OR owner = $2)`, runID, owner)); err != nil {
			return err
		}
		var err error
		out, err = runCalls(ctx, tx, runID, nil, false)
		return err
	})
	return out, err
}

// Decisions.
const (
	DecisionConfirm = "confirm"
	DecisionReject  = "reject"
)

// DecideToolCall records the owner's decision on a pending tool call; when no call is pending any
// more the run is queued again.
func (s *Store) DecideToolCall(ctx context.Context, tenant, owner, runID, callID, decision string) (*run.ToolCall, error) {
	if decision != DecisionConfirm && decision != DecisionReject {
		return nil, fail("INVALID", "decision must be confirm or reject")
	}
	var out *run.ToolCall
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 FOR UPDATE`, runID))
		if err != nil {
			return err
		}
		if r.Owner != owner {
			return fail("FORBIDDEN", "only the run's owner can decide")
		}
		if r.Status != run.StatusAwaitingInput {
			return fail("CONFLICT", "run is %s, not awaiting input", r.Status)
		}
		if err := s.hook("decide:locked", runID); err != nil {
			return err
		}
		c, err := scanCall(tx.QueryRow(ctx, `SELECT `+callCols+` FROM tool_calls WHERE run_id = $1 AND id = $2 FOR UPDATE`, runID, callID))
		if err != nil {
			return err
		}
		if c.State != run.CallPendingConfirmation {
			return fail("CONFLICT", "tool call is %s", c.State)
		}
		state := run.CallConfirmed
		if decision == DecisionReject {
			state = run.CallRejected
		}
		now, err := s.clock(ctx, tx) // D267: judged by the clock the deadline and the expiry were written from
		if err != nil {
			return err
		}
		late := run.Overdue(r.DeadlineAt, now) // D35: the run could no longer act on the decision
		if late || (!c.ConfirmationExpiresAt.IsZero() && !now.Before(c.ConfirmationExpiresAt)) {
			state = run.CallExpired
		}
		if _, err := tx.Exec(ctx, `UPDATE tool_calls SET state = $3, decided_by = $4, decided_at = now() WHERE run_id = $1 AND id = $2`, runID, callID, state, owner); err != nil {
			return err
		}
		events := []agui.Event{agui.Custom(agui.CustomConfirmationDecided, map[string]any{"toolCallId": callID, "tool": c.Tool, "decision": decision, "state": state})}
		var pending int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tool_calls WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION'`, runID).Scan(&pending); err != nil {
			return err
		}
		if pending == 0 {
			if _, err := tx.Exec(ctx, `UPDATE runs SET status = 'QUEUED', wait_until = NULL WHERE id = $1`, runID); err != nil {
				return err
			}
			events = append(events, agui.RunStarted(r.ThreadID, runID))
		}
		if err := appendEvents(ctx, tx, tenant, runID, events); err != nil {
			return err
		}
		if state == run.CallExpired {
			out, _ = scanCall(tx.QueryRow(ctx, `SELECT `+callCols+` FROM tool_calls WHERE run_id = $1 AND id = $2`, runID, callID))
			if late {
				return fail("CONFLICT", "the run exceeded its time limit")
			}
			return fail("CONFLICT", "confirmation expired")
		}
		out, err = scanCall(tx.QueryRow(ctx, `SELECT `+callCols+` FROM tool_calls WHERE run_id = $1 AND id = $2`, runID, callID))
		return err
	})
	return out, err
}

// CancelRun cancels a queued or waiting run at once and asks a running one to stop.
func (s *Store) CancelRun(ctx context.Context, tenant, owner, runID string) (*run.Run, error) {
	var out *run.Run
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 FOR UPDATE`, runID))
		if err != nil {
			return err
		}
		if owner != "" && r.Owner != owner {
			return fail("FORBIDDEN", "only the run's owner can cancel")
		}
		switch r.Status {
		case run.StatusCompleted, run.StatusFailed, run.StatusCanceled:
		case run.StatusRunning:
			if !r.CancelRequested {
				if _, err := tx.Exec(ctx, `UPDATE runs SET cancel_requested = true WHERE id = $1`, runID); err != nil {
					return err
				}
				if err := appendEvents(ctx, tx, tenant, runID, []agui.Event{agui.Custom("idp.host/cancel.requested", map[string]any{"runId": runID})}); err != nil {
					return err
				}
			}
		default: // QUEUED, AWAITING_INPUT, AWAITING_SUBAGENT
			if err := s.cancelResting(ctx, tx, tenant, r, "canceled by the owner"); err != nil {
				return err
			}
		}
		out, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1`, runID))
		return err
	})
	return out, err
}

// cancelResting cancels a run that no worker holds, cascades to its active sub-agent runs (a running
// child is asked to stop) and tells its own parent, if any, that it ended.
func (s *Store) cancelResting(ctx context.Context, tx pgx.Tx, tenant string, r *run.Run, reason string) error {
	return s.endResting(ctx, tx, tenant, r, run.StatusCanceled, "CANCELED", reason, "the parent run was canceled")
}

// endResting ends a run that no worker holds (queued, waiting for its owner or for its children) in the transaction that holds its row: its pending
// confirmations are closed, the run gets its end state and loses every sealed column in the same statement (D247), its active sub-agent runs are ended
// with it (a running child is asked to stop), and its own parent is told. status and code say how it ended; childReason is what the children are told.
func (s *Store) endResting(ctx context.Context, tx pgx.Tx, tenant string, r *run.Run, status, code, message, childReason string) error {
	decided, state := "cancel", "REJECTED"
	if code == run.FailTimeout {
		decided, state = "sweep", "EXPIRED"
	}
	if _, err := tx.Exec(ctx, `UPDATE tool_calls SET state = $3, decided_by = $2, decided_at = now() WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION'`, r.ID, decided, state); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET status = $3, failure_code = $4, failure_message = $2, finished_at = now(), fencing_epoch = fencing_epoch + 1,
		lease_owner = NULL, lease_until = NULL, wait_until = NULL, `+purgeSealed+` WHERE id = $1`, r.ID, message, status, code); err != nil {
		return err
	}
	if err := appendEvents(ctx, tx, tenant, r.ID, []agui.Event{agui.RunError(message, code)}); err != nil {
		return err
	}
	if r.Purpose == run.PurposeEvaluation {
		if err := evaluationRunEnded(ctx, tx, r, status, code); err != nil {
			return err
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+runCols+` FROM runs WHERE parent_run_id = $1 AND status IN `+activeStatuses+` ORDER BY created_at FOR UPDATE`, r.ID)
	if err != nil {
		return err
	}
	var children []*run.Run
	for rows.Next() {
		c, err := scanRun(rows)
		if err != nil {
			rows.Close()
			return err
		}
		children = append(children, c)
	}
	rows.Close()
	now, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	for _, c := range children {
		if c.Status == run.StatusRunning && c.LeaseUntil.After(now) {
			if !c.CancelRequested {
				if _, err := tx.Exec(ctx, `UPDATE runs SET cancel_requested = true WHERE id = $1`, c.ID); err != nil {
					return err
				}
				if err := appendEvents(ctx, tx, tenant, c.ID, []agui.Event{agui.Custom("idp.host/cancel.requested", map[string]any{"runId": c.ID, "parentRunId": r.ID})}); err != nil {
					return err
				}
			}
			continue
		}
		if err := s.endResting(ctx, tx, tenant, c, run.StatusCanceled, "CANCELED", childReason, childReason); err != nil {
			return err
		}
	}
	return childEnded(ctx, tx, tenant, r, status, code)
}

// childEnded is called in the transaction that ends a run with a parent: it tells the parent's event
// stream and, when no child of the parent is active any more, queues the parent again.
func childEnded(ctx context.Context, tx pgx.Tx, tenant string, child *run.Run, status, failureCode string) error {
	if child.ParentRunID == "" {
		return nil
	}
	parent, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 FOR UPDATE`, child.ParentRunID))
	if err != nil {
		return err
	}
	if run.Terminal(parent.Status) {
		return nil // the parent ended first (canceled); nothing listens
	}
	if err := appendEvents(ctx, tx, tenant, parent.ID, []agui.Event{agui.Custom(agui.CustomSubagentFinished, map[string]any{"runId": child.ID, "status": status, "failureCode": failureCode})}); err != nil {
		return err
	}
	if parent.Status != run.StatusAwaitingSubagent {
		return nil // still running (it will see the child when it rests) or waiting for its owner
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE parent_run_id = $1 AND status IN `+activeStatuses, parent.ID).Scan(&active); err != nil {
		return err
	}
	if active == 0 {
		_, err = tx.Exec(ctx, `UPDATE runs SET status = 'QUEUED' WHERE id = $1`, parent.ID)
	}
	return err
}

// ---- worker side ----

// Claim leases the oldest claimable run (queued, or running with an expired lease) for workerID.
// It returns nil when there is nothing to do.
func (s *Store) Claim(ctx context.Context, workerID string, lease time.Duration) (*run.Claim, error) {
	var c *run.Claim
	err := s.inWorker(ctx, func(tx pgx.Tx) error {
		var tenant, id string
		var epoch int64
		err := tx.QueryRow(ctx, `WITH cand AS (
			SELECT tenant_id, id FROM runs
			WHERE status = 'QUEUED' OR (status = 'RUNNING' AND lease_until <= now())
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
			UPDATE runs r SET status = 'RUNNING', fencing_epoch = r.fencing_epoch + 1, lease_owner = $1, lease_until = now() + $2::interval,
			  started_at = coalesce(r.started_at, now()), wait_until = NULL
			FROM cand WHERE r.tenant_id = cand.tenant_id AND r.id = cand.id
			RETURNING r.tenant_id::text, r.id, r.fencing_epoch`, workerID, lease.String()).Scan(&tenant, &id, &epoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		c = &run.Claim{TenantID: tenant, RunID: id, WorkerID: workerID, Epoch: epoch}
		return nil
	})
	return c, err
}

// owned locks the claimed run and verifies the claim is still current.
func (s *Store) owned(ctx context.Context, tx pgx.Tx, c *run.Claim) (*run.Run, error) {
	r, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 FOR UPDATE`, c.RunID))
	if err != nil {
		if se := new(Error); errors.As(err, &se) && se.Code == "NOT_FOUND" {
			return nil, run.ErrFenced // H6: an erased run is invisible to this role; a claim on it is a lost claim, like any other
		}
		return nil, err
	}
	if r.Status != run.StatusRunning || r.FencingEpoch != c.Epoch || r.LeaseOwner != c.WorkerID || !r.LeaseUntil.After(s.now()) {
		return nil, run.ErrFenced
	}
	return r, nil
}

// Heartbeat extends the lease; ErrFenced if the claim is no longer valid.
func (s *Store) Heartbeat(ctx context.Context, c *run.Claim, lease time.Duration) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE runs SET lease_until = now() + $2::interval WHERE id = $1`, c.RunID, lease.String())
		return err
	})
}

// CancelRequested reports whether the owner asked to cancel the claimed run (D46). It reads the run without locking it, so
// that the harness can ask every second while it writes; it answers run.ErrFenced for a claim that is no longer current.
func (s *Store) CancelRequested(ctx context.Context, c *run.Claim) (bool, error) {
	var requested bool
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		var status, owner string
		var epoch int64
		var until *time.Time
		if err := tx.QueryRow(ctx, `SELECT status, fencing_epoch, coalesce(lease_owner, ''), lease_until, cancel_requested FROM runs WHERE id = $1`, c.RunID).
			Scan(&status, &epoch, &owner, &until, &requested); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return run.ErrFenced // erased (H6)
			}
			return err
		}
		if status != run.StatusRunning || epoch != c.Epoch || owner != c.WorkerID || until == nil || !until.After(s.now()) {
			return run.ErrFenced
		}
		return nil
	})
	return requested, err
}

// Context loads the run, its release, the thread and the unresolved tool calls.
func (s *Store) Context(ctx context.Context, c *run.Claim) (*run.Context, error) {
	var out run.Context
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		out.Run = *r
		var env *agent.Envelope
		if r.Purpose == run.PurposeEvaluation {
			if env, out.Release, err = candidateEnvelope(ctx, tx, r.ReleaseID); err != nil {
				return err
			}
		} else {
			if env, err = envelopeOf(ctx, tx, r.ReleaseID); err != nil {
				return err
			}
			if out.Release, err = agent.Open(env); err != nil {
				return fail("GONE", "release is corrupt: %s", err)
			}
		}
		if out.Release.ReleaseID != r.ReleaseID || env.Digest != r.ReleaseDigest {
			return fail("GONE", "release digest changed")
		}
		if out.Messages, out.ReasoningBytes, err = s.threadMessagesWithState(ctx, tx, c.TenantID, r.ThreadID); err != nil { // D174: the only reader of the sealed column
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM thread_messages WHERE thread_id = $1 AND run_id IS DISTINCT FROM $2`, r.ThreadID, c.RunID).Scan(&out.RunFrom); err != nil { // D405
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT reasoning_gap_noted FROM threads WHERE id = $1`, r.ThreadID).Scan(&out.ReasoningNoted); err != nil {
			return err
		}
		policy, err := policyOf(ctx, tx, c.TenantID)
		if err != nil {
			return err
		}
		out.BlockedPatterns = policy.BlockedPatterns
		out.ReasoningReplayOff = policy.ReasoningReplay == "off"
		// D77: a thread that has given numbers says so to every run of it
		if given, err := citationsGiven(ctx, tx, c.TenantID, c.RunID); err != nil {
			return err
		} else {
			out.ThreadNumbered = given > 0
		}
		out.ToolCalls, err = runCalls(ctx, tx, c.RunID, []string{run.CallPendingConfirmation, run.CallConfirmed, run.CallRejected, run.CallExpired, run.CallExecuting, run.CallDelegated, run.CallDenied}, true)
		if err != nil {
			return err
		}
		// the records of the calls of the last assistant message that has tool calls, in any state (D47)
		for i := len(out.Messages) - 1; i >= 0; i-- {
			if m := out.Messages[i]; m.Role == agui.RoleAssistant && len(m.ToolCalls) > 0 {
				rows, err := tx.Query(ctx, `SELECT `+callCols+` FROM tool_calls WHERE message_id = $1 AND run_id IN (SELECT id FROM runs WHERE thread_id = $2) ORDER BY step, created_at, id`, m.ID, r.ThreadID)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					tc, err := scanCall(rows)
					if err != nil {
						return err
					}
					out.LastCalls = append(out.LastCalls, *tc)
				}
				return rows.Err()
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// AppendEvents appends events under the claim.
func (s *Store) AppendEvents(ctx context.Context, c *run.Claim, events []agui.Event) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
}

// AppendMessages stores messages produced by the run on its thread, with events, atomically.
func (s *Store) AppendMessages(ctx context.Context, c *run.Claim, msgs []agui.Message, events []agui.Event) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		if _, err := insertMessages(ctx, tx, newStateSealer(s.Box), c.TenantID, r.ThreadID, c.RunID, msgs); err != nil { // D174: the model's own messages keep their state
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
}

// AppendAssistantTurn stores the assistant message of a step together with the records of its tool calls and the events
// of both, in one transaction (D47): a worker that stops between the two writes can no longer leave a thread whose last
// message carries tool calls that nothing records and nothing answers.
func (s *Store) AppendAssistantTurn(ctx context.Context, c *run.Claim, msg agui.Message, calls []run.ToolCall, events []agui.Event) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		if _, err := insertMessages(ctx, tx, newStateSealer(s.Box), c.TenantID, r.ThreadID, c.RunID, []agui.Message{msg}); err != nil { // D174
			return err
		}
		if err := s.insertToolCalls(ctx, tx, c, calls); err != nil {
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
}

// StartStep increments the step counter and records the step's start, emitting STEP_STARTED, and gives the step the messages of the member that wait for
// the run (D401), unless a cancel is pending. It returns run.ErrStepLimit when the release's limit is reached, and whether a cancel is pending.
// maxTokensPerTree (at most one, 0 without it) is the ceiling over a tree in the run's own release (D410); the step may be the run's closing one (D412).
func (s *Store) StartStep(ctx context.Context, c *run.Claim, maxSteps int, maxTokensPerRun int64, provider, model string, maxTokensPerTree ...int64) (start run.StepStart, cancelRequested bool, err error) {
	var ownTree int64
	if len(maxTokensPerTree) > 0 {
		ownTree = maxTokensPerTree[0]
	}
	err = s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		cancelRequested = r.CancelRequested
		again := r.ClosingStep > 0 // D412: a worker stopped in the closing step; it is that step, already admitted, that is taken
		if r.StepCount >= maxSteps && !again {
			return run.ErrStepLimit
		}
		// budgets (D15): the tenant's daily tokens and the run's own cap, checked before every model call
		policy, err := policyOf(ctx, tx, c.TenantID)
		if err != nil {
			return err
		}
		if policy.TokensPerDay > 0 {
			used, err := s.tokensLastDay(ctx, tx)
			if err != nil {
				return err
			}
			if used >= policy.TokensPerDay {
				return &run.Failure{Code: run.FailBudget, Message: "the tenant's daily token budget is exhausted"}
			}
		}
		cap := policy.MaxTokensPerRun
		if maxTokensPerRun > 0 {
			cap = maxTokensPerRun
		}
		if cap > 0 && !again {
			var used int64
			if err := tx.QueryRow(ctx, `SELECT tokens_used FROM runs WHERE id = $1`, c.RunID).Scan(&used); err != nil {
				return err
			}
			if used >= cap {
				return &run.Failure{Code: run.FailBudget, Message: "the run's token cap is reached"}
			}
		}
		if again {
			start.Step, start.Closing = r.ClosingStep, true
			if start.Answered, err = closeAgain(ctx, tx, c, r, provider, model); err != nil || start.Answered || cancelRequested {
				return err
			}
			start.Messages, err = deliverMessages(ctx, tx, c, r, start.Step) // D401: what the attempt before was given is on the thread
			return err
		}
		if start.Closing, err = closes(ctx, tx, r, ownTree, policy); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE runs SET step_count = step_count + 1, closing_step = CASE WHEN $2 THEN step_count + 1 END WHERE id = $1 RETURNING step_count`, c.RunID, start.Closing).Scan(&start.Step); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO run_steps (tenant_id, run_id, step, provider, model, worker) VALUES ($1, $2, $3, $4, $5, $6)`, c.TenantID, c.RunID, start.Step, provider, model, c.WorkerID); err != nil {
			return err
		}
		if err := appendEvents(ctx, tx, c.TenantID, c.RunID, []agui.Event{agui.StepStarted(run.StepName(start.Step))}); err != nil || cancelRequested {
			return err
		}
		start.Messages, err = deliverMessages(ctx, tx, c, r, start.Step) // D401
		return err
	})
	return start, cancelRequested, err
}

// durMs is a duration in milliseconds with the fraction kept, or nil (stored as NULL) when it is not known.
func durMs(d *time.Duration) *float64 {
	if d == nil {
		return nil
	}
	f := float64(*d) / float64(time.Millisecond)
	return &f
}

// failedJSON is the failed_candidates column (D56): NULL when no candidate failed.
func failedJSON(f []run.CandidateFailure) any {
	if len(f) == 0 {
		return nil
	}
	b, _ := json.Marshal(f)
	return string(b)
}

// FinishStep records the model call's outcome.
//
// H6: when the claim is lost because the run was erased (its conversation deleted while the call was in flight), the tokens and timings of the
// call are still recorded on the worker's own step row (matched by run, step and worker, and only while the row is open), so that deleting
// a conversation cannot refund the tenant's daily budget; the caller still gets run.ErrFenced and nothing else is written.
func (s *Store) FinishStep(ctx context.Context, c *run.Claim, st run.Step, events []agui.Event) error {
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		if err := stepUsage(ctx, tx, c, st, false); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE runs SET tokens_used = tokens_used + $2 WHERE id = $1`, c.RunID, int64(st.PromptTokens+st.CompletionTokens)); err != nil {
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
	if errors.Is(err, run.ErrFenced) {
		if erased, eerr := s.RunErased(ctx, c.TenantID, c.RunID); eerr == nil && erased {
			_ = s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error { return stepUsage(ctx, tx, c, st, true) })
		}
	}
	return err
}

// stepUsage writes a model call's outcome to its step row: tokens, timings, the provider's account of reuse. fenced restricts the write to the
// row this claim's worker opened and has not closed.
func stepUsage(ctx context.Context, tx pgx.Tx, c *run.Claim, st run.Step, fenced bool) error {
	var stop, code any
	if st.StopReason != "" {
		stop = st.StopReason
	}
	if st.ErrorCode != "" {
		code = st.ErrorCode
	}
	var sv model.ServerTimings
	if st.Server != nil {
		sv = *st.Server
	}
	cond := ``
	if fenced {
		cond = ` AND worker = $22 AND finished_at IS NULL`
	}
	args := []any{c.RunID, st.Step, st.Provider, st.Model, st.PromptTokens, st.CompletionTokens, st.Latency.Milliseconds(), stop, code,
		durMs(st.FirstOutput), durMs(st.FirstText), durMs(st.AfterFirst), st.CachedTokens, st.CacheCreationTokens,
		sv.PromptN, sv.PromptMs, sv.CacheN, sv.PredictedN, sv.PredictedMs, failedJSON(st.Failed), st.UsageEstimated}
	if fenced {
		args = append(args, c.WorkerID)
	}
	// D54: nil pointers are stored as NULL ("not known"), never as 0. An open row holds no tokens, but for a closing step that is taken again (closeAgain): what
	// its earlier attempt used is not lost to the tenant's day.
	_, err := tx.Exec(ctx, `UPDATE run_steps SET provider = $3, model = $4, prompt_tokens = $5 + CASE WHEN finished_at IS NULL THEN prompt_tokens ELSE 0 END,
		completion_tokens = $6 + CASE WHEN finished_at IS NULL THEN completion_tokens ELSE 0 END, latency_ms = $7, stop_reason = $8, error_code = $9, finished_at = now(),
		first_output_ms = $10, first_text_ms = $11, after_first_ms = $12, cached_tokens = $13, cache_creation_tokens = $14,
		server_prompt_n = $15, server_prompt_ms = $16, server_cache_n = $17, server_predicted_n = $18, server_predicted_ms = $19,
		failed_candidates = $20, usage_estimated = $21
		WHERE run_id = $1 AND step = $2`+cond, args...)
	return err
}

// RecordToolCalls stores the tool calls of a step in their initial states. The harness uses it for calls that have no
// assistant message of their own to be written with (the files salvaged at the step limit, D41; calls of a message stored
// before D47 whose records are missing); AppendAssistantTurn stores a step's message and calls together.
func (s *Store) RecordToolCalls(ctx context.Context, c *run.Claim, calls []run.ToolCall, events []agui.Event) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		if err := s.insertToolCalls(ctx, tx, c, calls); err != nil {
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
}

func (s *Store) insertToolCalls(ctx context.Context, tx pgx.Tx, c *run.Claim, calls []run.ToolCall) error {
	for _, tc := range calls {
		var exp any
		if !tc.ConfirmationExpiresAt.IsZero() {
			exp = tc.ConfirmationExpiresAt
		}
		if tc.ConfirmationTTL > 0 {
			// D267: the time the sweeper judges it by is the database's, so it is written from it: the TTL from the database's now, and no later than the run's deadline
			now, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			at := now.Add(tc.ConfirmationTTL)
			var deadline time.Time
			if err := tx.QueryRow(ctx, `SELECT deadline_at FROM runs WHERE id = $1`, c.RunID).Scan(&deadline); err != nil {
				return err
			}
			if !deadline.IsZero() && deadline.Before(at) {
				at = deadline // D35
			}
			exp = at
		}
		var child any
		if tc.ChildRunID != "" {
			child = tc.ChildRunID
		}
		var res any // the reason of a call recorded as DENIED (D47)
		if tc.Result != "" {
			res = tc.Result
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tool_calls (tenant_id, run_id, id, step, message_id, tool, arguments, arguments_sha256, state, confirmation_expires_at, child_run_id, result)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`, c.TenantID, c.RunID, tc.ID, tc.Step, tc.MessageID, tc.Tool, tc.Arguments, tc.ArgumentsSHA256, tc.State, exp, child, res); err != nil {
			if isUniqueViolation(err) {
				return &Error{Code: "CONFLICT", Message: fmt.Sprintf("tool call id %s repeated", tc.ID), cause: run.ErrCallIDRepeated}
			}
			return err
		}
	}
	return nil
}

// UpdateToolCall sets a call's state and result.
func (s *Store) UpdateToolCall(ctx context.Context, c *run.Claim, id, state, result string, isError bool, events []agui.Event) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		if err := updateToolCall(ctx, tx, c, id, state, result, isError); err != nil {
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
}

func updateToolCall(ctx context.Context, tx pgx.Tx, c *run.Claim, id, state, result string, isError bool) error {
	finished := state == run.CallDone || state == run.CallFailed || state == run.CallDenied || state == run.CallRejected || state == run.CallExpired
	var res any
	if result != "" {
		res = result
	}
	_, err := tx.Exec(ctx, `UPDATE tool_calls SET state = $3, result = $4, is_error = $5, finished_at = CASE WHEN $6 THEN now() ELSE finished_at END WHERE run_id = $1 AND id = $2`,
		c.RunID, id, state, res, isError, finished)
	return err
}

// AnswerToolCall sets a call's final state and result and appends its tool message and the events, in one transaction
// (D47): the call and its answer can no longer be separated by a worker that stops between two writes.
//
// D49: src, when not nil, is merged into the run's sources in the same transaction.
func (s *Store) AnswerToolCall(ctx context.Context, c *run.Claim, id, state, result string, isError bool, msg agui.Message, src *run.SourceBatch, events []agui.Event) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		if err := updateToolCall(ctx, tx, c, id, state, result, isError); err != nil {
			return err
		}
		if _, err := appendMessages(ctx, tx, c.TenantID, r.ThreadID, c.RunID, []agui.Message{msg}); err != nil {
			return err
		}
		if err := recordSources(ctx, tx, c, src); err != nil {
			return err
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, events)
	})
}

// Release gives the claim up at once (D47): the lease ends now, so that the next Claim takes the run without waiting for it
// to run out. The run stays RUNNING and nothing a client reads changes, as when a worker dies; the claim's epoch fences
// it like every write, and the next Claim raises the epoch.
func (s *Store) Release(ctx context.Context, c *run.Claim) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE runs SET lease_until = now() WHERE id = $1`, c.RunID)
		return err
	})
}

// Finish ends the worker's turn: a terminal status, or AWAITING_INPUT. The lease is released and
// the final events are appended in the same transaction.
func (s *Store) Finish(ctx context.Context, c *run.Claim, status, failureCode, failureMessage string, events []agui.Event) error {
	// D249: a transaction the database ends to resolve a deadlock (the sweeper holds a row this one wants while it wants one the sweeper has) is made again
	return withDeadlockRetry(func() error { return s.finish(ctx, c, status, failureCode, failureMessage, events, false) })
}

// FinishUnlessWaiting completes the run unless messages of the member wait for it: then it writes nothing and answers run.ErrMessagesWaiting (D403). The run's row is locked
// when it looks, as it is when a message is taken in, so either the message is seen here or its sender is told that the run has ended.
func (s *Store) FinishUnlessWaiting(ctx context.Context, c *run.Claim, events []agui.Event) error {
	return withDeadlockRetry(func() error { return s.finish(ctx, c, run.StatusCompleted, "", "", events, true) })
}

func (s *Store) finish(ctx context.Context, c *run.Claim, status, failureCode, failureMessage string, events []agui.Event, unlessWaiting bool) error {
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		// a sub-agent run's parent is locked first, as a cancel of the parent locks it before its children (childEnded takes it later
		// anyway); the parent id never changes, so reading it unlocked is safe
		var parent *string
		if err := tx.QueryRow(ctx, `SELECT parent_run_id FROM runs WHERE id = $1`, c.RunID).Scan(&parent); err == nil && parent != nil && *parent != "" {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, *parent); err != nil {
				return err
			}
		}
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		if err := s.hook("finish:locked", c.RunID); err != nil {
			return err
		}
		if unlessWaiting {
			var waiting bool
			if err := tx.QueryRow(ctx, messagesWait, c.RunID).Scan(&waiting); err != nil {
				return err
			}
			if waiting {
				return run.ErrMessagesWaiting
			}
		}
		if status == run.StatusAwaitingSubagent {
			// a child may have ended while this turn was still running: then there is nothing to wait for
			var active int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE parent_run_id = $1 AND status IN `+activeStatuses, c.RunID).Scan(&active); err != nil {
				return err
			}
			if active == 0 {
				status = run.StatusQueued
			}
		}
		var code, msg any
		if failureCode != "" {
			code = failureCode
		}
		if failureMessage != "" {
			msg = failureMessage
		}
		finished := run.Terminal(status)
		// one statement sets the end state, the wait_until of a run that waits for a decision (the earliest expiry of its pending confirmations, D245) and, when
		// the run ends, clears every sealed column (D247): the constraint that no ended run holds one is checked per statement
		set := `status = $2, failure_code = $3, failure_message = $4, lease_owner = NULL, lease_until = NULL,
			finished_at = CASE WHEN $5 THEN now() ELSE finished_at END,
			wait_until = CASE WHEN $2 = 'AWAITING_INPUT' THEN (SELECT min(confirmation_expires_at) FROM tool_calls WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION') END`
		if finished {
			set += ", " + purgeSealed
		}
		if _, err := tx.Exec(ctx, `UPDATE runs SET `+set+` WHERE id = $1`, c.RunID, status, code, msg, finished); err != nil {
			return err
		}
		if err := appendEvents(ctx, tx, c.TenantID, c.RunID, events); err != nil {
			return err
		}
		if r.ParentRunID != "" {
			if finished {
				return childEnded(ctx, tx, c.TenantID, r, status, failureCode)
			}
			if status == run.StatusAwaitingInput {
				return appendEvents(ctx, tx, c.TenantID, r.ParentRunID, []agui.Event{agui.Custom(agui.CustomSubagentAwaitingInput, map[string]any{"runId": r.ID})})
			}
		}
		if r.Purpose == run.PurposeEvaluation && finished {
			r.StepCount, _ = stepCount(ctx, tx, r.ID)
			return evaluationRunEnded(ctx, tx, r, status, failureCode)
		}
		return nil
	})
}

func stepCount(ctx context.Context, tx pgx.Tx, runID string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT step_count FROM runs WHERE id = $1`, runID).Scan(&n)
	return n, err
}

// CreateChildRun creates the sub-agent run a DELEGATED tool call of the claimed run points at (D22):
// a new thread named after the child run, the parent's owner, the pinned release of the other agent,
// the parent's context, executionRef and trace, and - when both use the same gateway - the parent's
// credential. The call is marked DELEGATED in the same transaction. The child's id is derived from
// the parent run and the tool call, so a retried turn finds the child it already created.
func (s *Store) CreateChildRun(ctx context.Context, c *run.Claim, in run.ChildRunInput) (*run.Run, error) {
	var out *run.Run
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		parent, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		childID := run.ChildRunID(parent.ID, in.ToolCallID)
		existing, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1`, childID))
		if err == nil {
			out = existing
		} else if se := new(Error); !errors.As(err, &se) {
			return err
		} else {
			ag, err := getAgent(ctx, tx, in.Agent.AgentID, false)
			if err != nil {
				return fail("CONFLICT", "sub-agent %s no longer exists", in.Agent.Name)
			}
			var releaseID string
			if err := tx.QueryRow(ctx, `SELECT id::text FROM agent_releases WHERE agent_id = $1 AND digest = $2 AND status IN ('APPROVED', 'SUPERSEDED')`, ag.ID, in.Agent.Digest).Scan(&releaseID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fail("CONFLICT", "sub-agent %s has no approved release with digest %s", in.Agent.Name, in.Agent.Digest)
				}
				return err
			}
			env, err := envelopeOf(ctx, tx, releaseID)
			if err != nil {
				return err
			}
			doc, err := agent.Open(env)
			if err != nil {
				return fail("GONE", "release of sub-agent %s is corrupt: %s", in.Agent.Name, err)
			}
			policy, err := policyOf(ctx, tx, c.TenantID)
			if err != nil {
				return err
			}
			if err := s.checkQuota(ctx, tx, c.TenantID, parent.Owner, policy, true); err != nil {
				return err
			}
			if limit, used, err := treeTokens(ctx, tx, parent, in.MaxTokensPerTree, policy); err != nil {
				return err
			} else if limit > 0 && used >= limit {
				return fail(run.FailBudget, run.TreeSpentRefusal) // D412
			}
			if _, err := tx.Exec(ctx, `INSERT INTO threads (tenant_id, id, owner, agent_id) VALUES ($1, $2, $3, $4)`, c.TenantID, childID, parent.Owner, ag.ID); err != nil {
				return err
			}
			// D76: a child that uses the parent's gateway does not hold a copy of the credential (two holders of one refresh token kill it
			// at the first rotation); it points at the run that holds it, the root's, as the CMI credential's does (D69)
			var credRef any
			if eff := doc.Effective(); in.Gateway != "" && eff.Tools.Gateway == in.Gateway && len(eff.Tools.Allow) > 0 {
				var holder *string
				if err := tx.QueryRow(ctx, `SELECT CASE WHEN credential IS NOT NULL THEN id ELSE credential_ref END FROM runs WHERE id = $1`, parent.ID).Scan(&holder); err != nil {
					return err
				}
				if holder != nil && *holder != "" {
					credRef = *holder
				}
			}
			input := run.Input{Tools: []agui.Tool{}, Context: parent.Input.Context, MaxOutputTokens: parent.Input.MaxOutputTokens,
				ContextCeiling: parent.Input.ContextCeiling, ContextTrigger: parent.Input.ContextTrigger, ContextVia: parent.Input.ContextVia}
			if input.Context == nil {
				input.Context = []agui.Context{}
			}
			// D44: a child that may call a tool sending content outside the enterprise is not handed CMI entries nobody
			// screened: its parent may have no such tool.
			childTools := doc.Effective().Tools
			input.ExternalTools = childTools.MatchesAny(in.ExternalTools[childTools.Gateway])
			var childEvents []agui.Event
			if input.ExternalTools && parent.Input.ContextCeiling == "" {
				var dropped int
				if input.Context, dropped = cmiclient.DropInherited(input.Context); dropped > 0 {
					childEvents = append(childEvents, cmiclient.InheritedEvent(dropped))
				}
			}
			msg := agui.Message{ID: "u_" + childID, Role: agui.RoleUser, Content: in.Input}
			hash, err := canonical.Digest(map[string]any{"agent": ag.ID, "messages": []agui.Message{msg}, "input": input, "release": releaseID, "executionRef": parent.ExecutionRef})
			if err != nil {
				return err
			}
			input.InternalData = run.InternalNone // D352: stored after the digest, as CreateRun does
			if in.InternalDataRead || parent.Input.InternalDataRead() != "" {
				input.InternalData = run.InternalParent
			}
			inputRaw, _ := json.Marshal(input)
			dbNow, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			deadline := dbNow.Add(time.Duration(doc.Definition.Limits.RunTimeoutSeconds) * time.Second)
			if !parent.DeadlineAt.IsZero() && parent.DeadlineAt.Before(deadline) {
				deadline = parent.DeadlineAt // D248: a child never outlives its parent: its credential is the parent's too
			}
			var trace, execRef, traceparent any
			if parent.TraceID != "" {
				trace = parent.TraceID
			}
			// D57: the child's turn continues the trace from the span of the parent's turn that delegated, else from the parent's own
			switch {
			case in.Traceparent != "":
				traceparent = in.Traceparent
			case parent.Traceparent != "":
				traceparent = parent.Traceparent
			}
			if parent.ExecutionRef != "" {
				execRef = parent.ExecutionRef
			}
			if _, err := tx.Exec(ctx, `INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input,
			trace_id, deadline_at, execution_ref, parent_run_id, depth, traceparent, credential_ref) VALUES ($1, $2, $2, $3, $4, $5, $6, 'QUEUED', $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
				c.TenantID, childID, ag.ID, releaseID, env.Digest, parent.Owner, "sub:"+in.ToolCallID, hash, inputRaw, trace, deadline, execRef, parent.ID, parent.Depth+1, traceparent, credRef); err != nil {
				return err
			}
			{ // D68: whoever holds or references the member's credential, its child references it too; the child's own release decides whether it has the tools
				// D68: the child points at the run that holds the credential (the root's), not at a copy of it
				if _, err := tx.Exec(ctx, `UPDATE runs SET cmi_credential_ref = (SELECT CASE WHEN cmi_credential IS NOT NULL THEN id ELSE cmi_credential_ref END FROM runs WHERE id = $2) WHERE id = $1`, childID, parent.ID); err != nil {
					return err
				}
			}
			if _, err := appendMessages(ctx, tx, c.TenantID, childID, childID, []agui.Message{msg}); err != nil {
				return err
			}
			if err := appendEvents(ctx, tx, c.TenantID, childID, append([]agui.Event{agui.RunStarted(childID, childID)}, childEvents...)); err != nil {
				return err
			}
			if out, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1`, childID)); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE tool_calls SET state = 'DELEGATED', child_run_id = $3 WHERE run_id = $1 AND id = $2 AND state <> 'DELEGATED'`, c.RunID, in.ToolCallID, childID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil // already delegated by an earlier attempt of this turn
		}
		return appendEvents(ctx, tx, c.TenantID, c.RunID, []agui.Event{agui.Custom(agui.CustomSubagentStarted, map[string]any{"toolCallId": in.ToolCallID, "agent": in.Agent.Name, "runId": childID, "threadId": childID})})
	})
	if se := new(Error); errors.As(err, &se) && se.Code != "UNAVAILABLE" { // (a turn that did not come is not a refusal: the run is taken up again, D321)
		return nil, &run.Refusal{Code: se.Code, Message: se.Message}
	}
	return out, err
}

// ChildOutcome reports the state of a sub-agent run of the claimed run and, when it ended, its last
// assistant message.
func (s *Store) ChildOutcome(ctx context.Context, c *run.Claim, childID string) (*run.ChildOutcome, error) {
	var out run.ChildOutcome
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		child, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND parent_run_id = $2`, childID, c.RunID))
		if err != nil {
			return err
		}
		out = run.ChildOutcome{RunID: child.ID, Status: child.Status, FailureCode: child.FailureCode, FailureMessage: child.FailureMessage}
		if set, err := loadSources(ctx, tx, c.TenantID, child.ID); err != nil {
			return err
		} else {
			out.Sources = set.Batch() // D49
		}
		if !run.Terminal(child.Status) {
			return nil
		}
		out.Steps = child.StepCount // D422: what the parent's note says of the run
		if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE is_error OR state IN ('FAILED', 'DENIED', 'REJECTED', 'EXPIRED')) FROM tool_calls WHERE run_id = $1`, child.ID).Scan(&out.ToolCalls, &out.ToolCallsFailed); err != nil {
			return err
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT message FROM thread_messages WHERE thread_id = $1 AND message->>'role' = 'assistant' AND coalesce(message->>'content', '') <> '' ORDER BY seq DESC LIMIT 1`, child.ThreadID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var m agui.Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		out.Output = m.Content
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListChildRuns returns the sub-agent runs of a run, oldest first.
func (s *Store) ListChildRuns(ctx context.Context, tenant, owner, parentID string) ([]run.Run, error) {
	out := []run.Run{}
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if _, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND ($2 = '' OR owner = $2)`, parentID, owner)); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+runCols+` FROM runs WHERE parent_run_id = $1 ORDER BY created_at LIMIT 500`, parentID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRun(rows)
			if err != nil {
				return err
			}
			out = append(out, *r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return attachSourcesTo(ctx, tx, out)
	})
	return out, err
}

// gatewayCredential reads the gateway credential the claimed run uses (D76): its own, or the one of the run its credential_ref names
// (the root's), under the claim's fence. The holder's row is read without a lock: the renewal replaces the value as a whole.
func (s *Store) gatewayCredential(ctx context.Context, c *run.Claim) (*credential.Token, bool, error) {
	var out *credential.Token
	var shared bool
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		holder, err := holderOf(ctx, tx, gatewayKind, c.RunID)
		if err != nil {
			return err
		}
		shared = holder != c.RunID
		var snap credSnap
		if err := tx.QueryRow(ctx, `SELECT `+gatewayKind.cols+` FROM runs WHERE id = $1`, holder).Scan(gatewayKind.dests(&snap)...); err != nil {
			return err
		}
		if len(snap.sealed) == 0 {
			return gatewayKind.gone()
		}
		out, err = gatewayKind.open(s, snap)
		return err
	})
	return out, shared, err
}

// Credential returns the run's decrypted gateway token.
func (s *Store) Credential(ctx context.Context, c *run.Claim) (string, error) {
	tok, _, err := s.gatewayCredential(ctx, c)
	if err != nil {
		return "", err
	}
	if !tok.ExpiresAt.IsZero() && !s.now().Before(tok.ExpiresAt) {
		return "", &run.Failure{Code: run.FailCredential, Message: "the delegated credential expired at " + tok.ExpiresAt.UTC().Format(time.RFC3339)}
	}
	return tok.AccessToken, nil
}

// RunCredential returns the run's delegated gateway credential with its expiry and, when it is session-bound, its
// refresh token (D38). Unlike Credential it does not refuse an expired token: the caller may renew it. A sub-agent run's
// credential is the root's (D76); Shared on the token says so.
func (s *Store) RunCredential(ctx context.Context, c *run.Claim) (*credential.Token, error) {
	tok, shared, err := s.gatewayCredential(ctx, c)
	if tok != nil {
		tok.Shared = shared
	}
	return tok, err
}

// SaveCredential replaces the credential the run uses with a renewed one (D38); fenced by the claim. A renewal that the runs of a tree
// share goes through RenewRunCredential instead, which does not let two runs renew one refresh token; this writes unconditionally.
func (s *Store) SaveCredential(ctx context.Context, c *run.Claim, tok *credential.Token) error {
	set, args, err := gatewayKind.write(s, tok)
	if err != nil {
		return err
	}
	return s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		// the holder's row first, then the run's own (owned): the order of every other transaction that needs both
		holder, err := holderOf(ctx, tx, gatewayKind, c.RunID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, holder); err != nil {
			return err
		}
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE runs SET `+set+` WHERE id = $1`, append([]any{holder}, args...)...)
		return err
	})
}

// FileTickets returns the run's decrypted file tickets (D37); nil when it has none.
func (s *Store) FileTickets(ctx context.Context, c *run.Claim) (*run.FileTickets, error) {
	var out *run.FileTickets
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		var sealed []byte
		if err := tx.QueryRow(ctx, `SELECT file_tickets FROM runs WHERE id = $1`, c.RunID).Scan(&sealed); err != nil {
			return err
		}
		if sealed == nil {
			return nil
		}
		if s.Box == nil {
			return errors.New("credential key not configured")
		}
		plain, err := s.Box.Open(sealed)
		if err != nil {
			return &run.Failure{Code: run.FailCredential, Message: "the file tickets cannot be decrypted"}
		}
		out = &run.FileTickets{}
		return json.Unmarshal(plain, out)
	})
	return out, err
}

// ExpireConfirmations is what the sweeper did before there was one of its own: a pass of Sweep, reported as the number of runs it dealt with.
func (s *Store) ExpireConfirmations(ctx context.Context) (int, error) {
	res, err := s.Sweep(ctx)
	return res.Ended + res.Requeued, err
}

// sweepBatch is how many runs one pass looks at of each kind.
const sweepBatch = 200

// clock is the time a decision about a lease or a deadline is made at: the database's, which wrote them (a worker's lease_until is its clock plus the
// duration, set by the database's now()), unless a test has set its own (Store.Now). Comparing a database time with this process's clock would make a
// skew between the two end a run whose lease is good, or keep one whose lease is not (D259).
func (s *Store) clock(ctx context.Context, tx pgx.Tx) (time.Time, error) {
	if s.Now != nil {
		return s.Now(), nil
	}
	_ = s.hook("clock:db", "") // (a test sees that the database is asked)
	var now time.Time
	err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now)
	return now, err
}

// Sweep is one pass of the sweeper (D245, D246): it ends the runs at rest that are past their deadline and expires the confirmations that are past
// theirs. The runs it looks at are chosen by what is due, not by age: the waiting runs whose wait_until has come (NULL is due now: a run that waited
// before the column existed), and the runs that are not over whose deadline has come, the oldest due first, so that two hundred runs that wait for
// a long time do not hide one that is due. Each run is dealt with in a transaction of its own (a deadlock the database ends is made again, and any
// other failure is counted and passed over: the next run is not kept waiting by it).
func (s *Store) Sweep(ctx context.Context) (run.SweepResult, error) {
	type ref struct{ tenant, id string }
	var due []ref
	var res run.SweepResult
	err := s.inWorker(ctx, func(tx pgx.Tx) error {
		now, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			(SELECT tenant_id::text, id, coalesce(wait_until, 'epoch'::timestamptz) AS due FROM runs
				WHERE status = 'AWAITING_INPUT' AND (wait_until IS NULL OR wait_until <= $1) ORDER BY 3 LIMIT `+fmt.Sprint(sweepBatch)+`)
			UNION
			(SELECT tenant_id::text, id, deadline_at FROM runs
				WHERE deadline_at <= $1 AND (status IN ('QUEUED', 'AWAITING_INPUT', 'AWAITING_SUBAGENT') OR (status = 'RUNNING' AND lease_until <= $1)) ORDER BY 3 LIMIT `+fmt.Sprint(sweepBatch)+`)
			ORDER BY 3`, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var r ref
			var d time.Time
			if err := rows.Scan(&r.tenant, &r.id, &d); err != nil {
				return err
			}
			if !seen[r.id] {
				seen[r.id] = true
				due = append(due, r)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return res, err
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var outcome string
		_ = s.hook("sweep:listed", d.id) // (a test moves the run between the list and the transaction)
		err := withDeadlockRetry(func() error {
			return s.InTenant(ctx, d.tenant, func(tx pgx.Tx) (e error) { outcome, e = s.sweepOne(ctx, tx, d.tenant, d.id); return e })
		})
		switch {
		case err != nil:
			res.Failed++
			if len(res.Errors) < 20 {
				res.Errors = append(res.Errors, "run "+d.id+": "+err.Error())
			}
		case outcome == "ended":
			res.Ended++
		case outcome == "requeued":
			res.Requeued++
		case outcome == "repaired":
			res.Repaired++
		default:
			res.Skipped++
		}
	}
	return res, nil
}

// sweepOne deals with one run in the transaction that holds its row. Everything it decides is decided again here, under the lock: the status, the
// deadline and the lease are read after it is taken, so that a decision that was made, a claim that was taken or a run that ended between the
// selection and this moment are seen. A sub-agent run's parent is locked first, as Finish and the cancel lock it.
func (s *Store) sweepOne(ctx context.Context, tx pgx.Tx, tenant, id string) (string, error) {
	var parent *string
	if err := tx.QueryRow(ctx, `SELECT parent_run_id FROM runs WHERE id = $1`, id).Scan(&parent); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "skipped", nil // erased since it was listed (H6)
		}
		return "", err
	}
	if parent != nil && *parent != "" {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, *parent); err != nil {
			return "", err
		}
	}
	r, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 FOR UPDATE`, id))
	if se := new(Error); errors.As(err, &se) && se.Code == "NOT_FOUND" {
		return "skipped", nil
	}
	if err != nil {
		return "", err
	}
	if err := s.hook("sweep:locked", id); err != nil {
		return "", err
	}
	now, err := s.clock(ctx, tx)
	if err != nil {
		return "", err
	}
	late := run.Overdue(r.DeadlineAt, now)
	switch r.Status {
	case run.StatusRunning:
		if r.LeaseUntil.After(now) || !late {
			return "skipped", nil // a worker holds it (its turn fails it at its deadline), or it is not due and will be claimed
		}
	case run.StatusQueued, run.StatusAwaitingSubagent:
		if !late {
			return "skipped", nil
		}
	case run.StatusAwaitingInput:
		if !late {
			return s.sweepConfirmations(ctx, tx, tenant, r, now)
		}
	default:
		return "skipped", nil // over, or not a run at rest
	}
	// D248: at rest and past its deadline: ended here, in this transaction, with the credentials cleared and without a worker having to take it
	if err := appendEvents(ctx, tx, tenant, id, []agui.Event{agui.Custom("idp.host/run.swept", map[string]any{"reason": "deadline", "was": r.Status})}); err != nil {
		return "", err
	}
	if err := s.endResting(ctx, tx, tenant, r, run.StatusFailed, run.FailTimeout, "the run exceeded its time limit", "the parent run exceeded its time limit"); err != nil {
		return "", err
	}
	return "ended", nil
}

// sweepConfirmations is D35 for a run that waits within its time: a confirmation past its expiry is expired (the run is not over: the model is told
// the call was not decided), the run goes on when none is left, and otherwise it waits for the earliest of the rest.
func (s *Store) sweepConfirmations(ctx context.Context, tx pgx.Tx, tenant string, r *run.Run, now time.Time) (string, error) {
	var wait *time.Time
	if err := tx.QueryRow(ctx, `SELECT wait_until FROM runs WHERE id = $1`, r.ID).Scan(&wait); err != nil {
		return "", err
	}
	tag, err := tx.Exec(ctx, `UPDATE tool_calls SET state = 'EXPIRED', decided_at = now() WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION' AND confirmation_expires_at <= $2`, r.ID, now)
	if err != nil {
		return "", err
	}
	var pending int
	var next *time.Time
	if err := tx.QueryRow(ctx, `SELECT count(*), min(confirmation_expires_at) FROM tool_calls WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION'`, r.ID).Scan(&pending, &next); err != nil {
		return "", err
	}
	var events []agui.Event
	if tag.RowsAffected() > 0 {
		events = append(events, agui.Custom(agui.CustomConfirmationDecided, map[string]any{"decision": "expired", "expired": tag.RowsAffected()}))
	}
	if pending == 0 { // nothing is left to wait for (what expired, or a run that waited for nothing): the run goes on
		if _, err := tx.Exec(ctx, `UPDATE runs SET status = 'QUEUED', wait_until = NULL WHERE id = $1`, r.ID); err != nil {
			return "", err
		}
		events = append(events, agui.RunStarted(r.ThreadID, r.ID))
		return "requeued", appendEvents(ctx, tx, tenant, r.ID, events)
	}
	outcome := "skipped"
	if wait == nil || !wait.Equal(*next) {
		if _, err := tx.Exec(ctx, `UPDATE runs SET wait_until = $2 WHERE id = $1`, r.ID, *next); err != nil {
			return "", err
		}
		outcome = "repaired"
	}
	if len(events) > 0 {
		return outcome, appendEvents(ctx, tx, tenant, r.ID, events)
	}
	return outcome, nil
}

// contextItems is how many context entries the CMI contributed at the tail of the context, read from the resolved event:
// "appended" when the HOST screened the package (the kept entries plus one note, D44), "items" otherwise (and for runs
// created before D44, whose event has no "appended").
func contextItems(events []agui.Event) int {
	for _, e := range events {
		if e["name"] == agui.CustomContextResolved {
			if v, ok := e["value"].(map[string]any); ok {
				if n, ok := v["appended"].(int); ok {
					return n
				}
				if n, ok := v["items"].(int); ok {
					return n
				}
			}
		}
	}
	return 0
}

// sealToken seals a delegated token with its expiry and refresh token as one document (D68).
func sealToken(box *credential.Box, t *credential.Token) ([]byte, error) {
	plain, _ := json.Marshal(map[string]any{"a": t.AccessToken, "r": t.RefreshToken, "e": t.ExpiresAt.Unix()})
	return box.Seal(plain)
}

// openToken reads the sealed token document; run.ErrCMICredentialUnusable when it cannot be opened (a rotated key, damage).
func (s *Store) openToken(sealed []byte) (*credential.Token, error) {
	if s.Box == nil {
		return nil, run.ErrCMICredentialUnusable
	}
	plain, err := s.Box.Open(sealed)
	if err != nil {
		return nil, run.ErrCMICredentialUnusable
	}
	var d struct {
		A string `json:"a"`
		R string `json:"r"`
		E int64  `json:"e"`
	}
	if err := json.Unmarshal(plain, &d); err != nil || d.A == "" {
		return nil, run.ErrCMICredentialUnusable
	}
	out := &credential.Token{AccessToken: d.A, RefreshToken: d.R}
	if d.E > 0 {
		out.ExpiresAt = time.Unix(d.E, 0)
	}
	return out, nil
}

// CMICredential returns the member's CMI credential of the run (D68): its own, or the root run's that it points at. nil with no
// error when the run has none; run.ErrCMICredentialUnusable when there is one that cannot be opened. It does not refuse an
// expired token: the caller may renew it.
func (s *Store) CMICredential(ctx context.Context, c *run.Claim) (*credential.Token, error) {
	var out *credential.Token
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		if _, err := s.owned(ctx, tx, c); err != nil {
			return err
		}
		holder, err := credentialHolder(ctx, tx, c.RunID)
		if err != nil {
			return err
		}
		var sealed []byte
		if err := tx.QueryRow(ctx, `SELECT cmi_credential FROM runs WHERE id = $1`, holder).Scan(&sealed); err != nil {
			return err
		}
		if len(sealed) == 0 {
			return nil
		}
		out, err = s.openToken(sealed)
		return err
	})
	return out, err
}

// BudgetLeft is how many tokens the run may still spend before a budget of D15 or D410 stops it: the least of what is left of the tenant's day, of the
// run's own cap and of the ceiling over its tree, counted from what the store has recorded; limited is false when none is set. A structured answer that did not hold is
// asked again within its step (D131), where the check StartStep makes before a step does not apply.
func (s *Store) BudgetLeft(ctx context.Context, c *run.Claim, maxTokensPerRun, maxTokensPerTree int64) (left int64, limited bool, err error) {
	err = s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		policy, err := policyOf(ctx, tx, c.TenantID)
		if err != nil {
			return err
		}
		note := func(v int64) {
			if !limited || v < left {
				left, limited = v, true
			}
		}
		if policy.TokensPerDay > 0 {
			used, err := s.tokensLastDay(ctx, tx)
			if err != nil {
				return err
			}
			note(policy.TokensPerDay - used)
		}
		cap := policy.MaxTokensPerRun
		if maxTokensPerRun > 0 {
			cap = maxTokensPerRun
		}
		r := run.Run{TenantID: c.TenantID, ID: c.RunID}
		var used int64
		if err := tx.QueryRow(ctx, `SELECT tokens_used, coalesce(parent_run_id, '') FROM runs WHERE id = $1`, c.RunID).Scan(&used, &r.ParentRunID); err != nil {
			return err
		}
		if cap > 0 {
			note(cap - used)
		}
		limit, used, err := treeTokens(ctx, tx, &r, maxTokensPerTree, policy)
		if limit > 0 {
			note(limit - used)
		}
		return err
	})
	return left, limited, err
}
