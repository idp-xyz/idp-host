package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agui"
	"idp-host/internal/canonical"
	"idp-host/internal/run"
)

// RewriteUsage is what the question rewrite (D66) used: it is recorded as step 0 of the run it was made for.
type RewriteUsage struct {
	Provider, Model                string
	PromptTokens, CompletionTokens int
	LatencyMs                      int64
}

// rewriteTokens is what the rewrite's usage adds to the run's tokens_used, so that the run's own cap (MaxTokensPerRun) counts it.
func rewriteTokens(u *RewriteUsage) int64 {
	if u == nil {
		return 0
	}
	return int64(u.PromptTokens + u.CompletionTokens)
}

// ErrThreadNotOwned: the thread exists and is another caller's.
var ErrThreadNotOwned = errors.New("the thread belongs to another user")

// requestHash is the digest an idempotent replay is compared by: the request without what is resolved afresh each time - the
// CMI's items at the tail of the context (D32) and the query the rewrite made (D66).
func requestHash(agentID string, in CreateRunInput) (string, error) {
	hashSrc := map[string]any{"agent": agentID, "messages": in.Messages, "input": in.Input, "release": in.ReleaseID, "executionRef": in.ExecutionRef}
	stripped := in.Input
	stripped.ContextQuery = ""
	if n := contextItems(in.Extra); n > 0 && n <= len(in.Input.Context) {
		stripped.Context = in.Input.Context[:len(in.Input.Context)-n]
	}
	hashSrc["input"] = stripped
	if len(in.EarlierRefs) > 0 { // D339: as the caller named them; what the conversation had of them is not the request's. Absent otherwise: the older digests hold
		hashSrc["earlierImages"] = in.EarlierRefs
	}
	return canonical.Digest(hashSrc)
}

// ownerLimit is how many of the tenant's concurrent runs one owner may have (D320): the owner's share of the tenant's limit, rounded up, at least one;
// 0 (no limit) without a share or where the tenant has no limit.
func ownerLimit(tenantLimit, share int) int {
	if tenantLimit <= 0 || share <= 0 {
		return 0
	}
	return max(1, (tenantLimit*share+99)/100)
}

// checkQuota is the governance of a new run (D15, D320): the tenant's concurrency, the owner's part of it, and the tenant's daily token budget. With
// creating, the transaction goes on to insert the run: the creations of a tenant take turns from here to their commit (D321), so that two at once cannot
// both be the last one allowed.
func (s *Store) checkQuota(ctx context.Context, tx pgx.Tx, tenant, owner string, policy Policy, creating bool) error {
	if policy.MaxConcurrentRuns > 0 { // (without the tenant's limit there is none of the owner's either)
		if creating {
			if err := s.lockQuota(ctx, tx, tenant); err != nil {
				return err
			}
		}
		all, own, err := activeRuns(ctx, tx, tenant, owner)
		if err != nil {
			return err
		}
		if all >= policy.MaxConcurrentRuns {
			return fail("QUOTA_EXCEEDED", "the tenant's limit of %d concurrent runs is reached", policy.MaxConcurrentRuns)
		}
		if limit := ownerLimit(policy.MaxConcurrentRuns, s.OwnerShare); limit > 0 && own >= limit {
			return fail("QUOTA_EXCEEDED", "the member's limit of %d concurrent runs is reached", limit)
		}
	}
	if policy.TokensPerDay > 0 {
		used, err := s.tokensLastDay(ctx, tx)
		if err != nil {
			return err
		}
		if used >= policy.TokensPerDay {
			return fail("QUOTA_EXCEEDED", "the tenant's daily token budget (%d) is exhausted", policy.TokensPerDay)
		}
	}
	return nil
}

// lockQuota waits for the transaction's turn among the creations of runs of the tenant (D321); the turn ends with the transaction. It is taken after the
// rows of the thread or of the parent run, right before the count, so that a creation that waits for a thread does not keep the whole tenant waiting; whoever
// has the turn waits for no row that another creation holds. A turn that does not come in time is UNAVAILABLE. The limit on the wait is the turn's
// alone: it is put back once the turn is had.
func (s *Store) lockQuota(ctx context.Context, tx pgx.Tx, tenant string) error {
	wait := s.QuotaLockTimeout
	if wait <= 0 {
		wait = 5 * time.Second // below the heartbeat of a parent's worker, whose row is locked meanwhile
	}
	var before string
	if err := tx.QueryRow(ctx, `SELECT current_setting('lock_timeout')`).Scan(&before); err != nil {
		return err
	}
	set := func(v string) error {
		_, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, v)
		return err
	}
	if err := set(fmt.Sprintf("%dms", wait.Milliseconds())); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runs/' || $1, 0))`, tenant); err != nil {
		if isLockTimeout(err) {
			return fail("UNAVAILABLE", "too many runs are being created at this moment; try again shortly")
		}
		return err
	}
	return set(before)
}

// CheckQuota refuses with QUOTA_EXCEEDED when the owner could not create a run now (D15, D320). The question rewrite asks it before it
// spends a model call (D66). It takes no turn: the check that counts is made when the run is created.
func (s *Store) CheckQuota(ctx context.Context, tenant, owner string) error {
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		policy, err := policyOf(ctx, tx, tenant)
		if err != nil {
			return err
		}
		return s.checkQuota(ctx, tx, tenant, owner, policy, false)
	})
}

// FindReplay returns the run an idempotent create would replay, before anything is resolved or paid for (D66): the run of this
// thread and owner with this key when the request is the same, a CONFLICT when it is not, nil when there is none. The request is
// as the API has it before the CMI's items are added.
func (s *Store) FindReplay(ctx context.Context, tenant string, in CreateRunInput) (*run.Run, error) {
	if in.IdempotencyKey == "" || in.ThreadID == "" {
		return nil, nil
	}
	var out *run.Run
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := threadGone(ctx, tx, in.ThreadID, in.Owner, "FORBIDDEN"); err != nil { // H6
			return err
		}
		a, err := getAgent(ctx, tx, in.AgentRef, false)
		if err != nil {
			return err
		}
		hash, err := requestHash(a.ID, in)
		if err != nil {
			return err
		}
		existing, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE thread_id = $1 AND owner = $2 AND idempotency_key = $3`, in.ThreadID, in.Owner, in.IdempotencyKey))
		if err != nil {
			if se := new(Error); errors.As(err, &se) {
				return nil // none
			}
			return err
		}
		var stored string
		if err := tx.QueryRow(ctx, `SELECT request_sha256 FROM runs WHERE id = $1`, existing.ID).Scan(&stored); err != nil {
			return err
		}
		if stored != hash {
			return fail("CONFLICT", "Idempotency-Key was used for a different request")
		}
		out = existing
		return attachSources(ctx, tx, out)
	})
	return out, err
}

// ThreadMessages returns the stored messages of a thread of this owner, for the question rewrite (D66); none for a thread that does
// not exist, ErrThreadNotOwned for one that is another's: the request's messages are never taken as the history of a thread the
// caller does not own.
func (s *Store) ThreadMessages(ctx context.Context, tenant, owner, threadID string) ([]agui.Message, error) {
	if threadID == "" {
		return nil, nil
	}
	var out []agui.Message
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		var o string
		if err := tx.QueryRow(ctx, `SELECT owner FROM threads WHERE id = $1`, threadID).Scan(&o); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if o != owner {
			return ErrThreadNotOwned
		}
		var err error
		out, err = threadMessages(ctx, tx, threadID)
		return err
	})
	return out, err
}

// ThreadImages is what the runs of a conversation of this owner say of images, newest first (D339, D340): the files each was given as images and the
// message they came with, and which files a provider refused in it for what they are (agui.ImageRefusalCodes). It reads and writes nothing else: it is asked before the run is created, never
// inside the creation (which holds the tenant's turn, D321). offered are the files it is asked for; the refusals are looked for from the oldest run
// that had one of them on: none is older than that. Sub-agent and evaluation runs have conversations of their own, and an erased run has no input.
func (s *Store) ThreadImages(ctx context.Context, tenant, owner, threadID string, offered []string) ([]run.ImageRun, error) {
	if threadID == "" || len(offered) == 0 {
		return nil, nil
	}
	var out []run.ImageRun
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, coalesce(input->'attachments', '[]'), coalesce(input->'imageRefs', '[]'), coalesce(input->>'imageMessage', ''), coalesce(input->'earlierImages', '[]')
			FROM runs WHERE thread_id = $1 AND owner = $2 AND (input ? 'imageRefs' OR input ? 'earlierImages') ORDER BY created_at DESC, id DESC`, threadID, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		byRef := map[string]map[string]string{} // run -> attachment:N or earlier:N -> the file
		since := 0                              // how many of the runs, from the newest, may have refused an offered file
		var ids []string
		for rows.Next() {
			var id, message string
			var attachments, refs, earlier []byte
			if err := rows.Scan(&id, &attachments, &refs, &message, &earlier); err != nil {
				return err
			}
			var atts []run.Attachment
			var images []string
			var past []run.PastImage
			if err := errors.Join(json.Unmarshal(attachments, &atts), json.Unmarshal(refs, &images), json.Unmarshal(earlier, &past)); err != nil {
				return fmt.Errorf("the input of run %s: %w", id, err)
			}
			r := run.ImageRun{ID: id, Message: message}
			names := map[string]string{}
			for i, a := range atts {
				names["attachment:"+strconv.Itoa(i+1)] = a.Ref
				if slices.Contains(images, a.Ref) {
					r.Images = append(r.Images, a)
					if slices.Contains(offered, a.Ref) {
						since = len(out) + 1
					}
				}
			}
			for i, p := range past {
				names["earlier:"+strconv.Itoa(i+1)] = p.Ref
			}
			byRef[id], ids = names, append(ids, id)
			out = append(out, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if since == 0 {
			return nil
		}
		refusals, err := tx.Query(ctx, `SELECT run_id, payload->'value'->>'ref' FROM run_events WHERE run_id = ANY($1) AND type = $2 AND payload->>'name' = $3 AND payload->'value'->>'reason' = $4
			AND payload->'value'->>'code' = ANY($5)`, ids[:since], agui.EventCustom, agui.CustomImageRefused, agui.ImageRefusedByProvider, agui.ImageRefusalCodes) // (D340: about the images; an event without a code is not)
		if err != nil {
			return err
		}
		defer refusals.Close()
		for refusals.Next() {
			var id string
			var ref *string
			if err := refusals.Scan(&id, &ref); err != nil {
				return err
			}
			if ref == nil {
				continue
			}
			if file := byRef[id][*ref]; file != "" {
				i := slices.Index(ids, id)
				out[i].Refused = append(out[i].Refused, file)
			}
		}
		return refusals.Err()
	})
	return out, err
}

// FindReplayRaw is the replay check made first of all (D69): the run of this thread, owner and key whose request, as the caller sent
// it (rawHash), is the same, before the gateway is exchanged with or listed, a credential is exchanged, the question is rewritten or
// anything is retrieved. A different request under the same key is a CONFLICT. A run created before the raw digest was kept has none and is
// found later, by the digest of the whole request, as before.
func (s *Store) FindReplayRaw(ctx context.Context, tenant, threadID, owner, key, rawHash string) (*run.Run, error) {
	if threadID == "" || key == "" || rawHash == "" {
		return nil, nil
	}
	var out *run.Run
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := threadGone(ctx, tx, threadID, owner, "FORBIDDEN"); err != nil { // H6: a replay of a run of a deleted conversation is a 410, not a new run
			return err
		}
		existing, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE thread_id = $1 AND owner = $2 AND idempotency_key = $3`, threadID, owner, key))
		if err != nil {
			if se := new(Error); errors.As(err, &se) {
				return nil
			}
			return err
		}
		var stored *string
		if err := tx.QueryRow(ctx, `SELECT request_raw_sha256 FROM runs WHERE id = $1`, existing.ID).Scan(&stored); err != nil {
			return err
		}
		if stored == nil {
			return nil
		}
		if *stored != rawHash {
			return fail("CONFLICT", "Idempotency-Key was used for a different request")
		}
		out = existing
		return attachSources(ctx, tx, out)
	})
	return out, err
}

// Preflight refuses what CreateRun would refuse for the thread, before anything is paid for (D69): a thread that is another user's
// (FORBIDDEN), one bound to another agent (CONFLICT) and one with a run still in flight (CONFLICT). It writes nothing.
func (s *Store) Preflight(ctx context.Context, tenant, threadID, owner, agentRef, key string) error {
	if threadID == "" {
		return nil
	}
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := threadGone(ctx, tx, threadID, owner, "FORBIDDEN"); err != nil { // H6
			return err
		}
		a, err := getAgent(ctx, tx, agentRef, false)
		if err != nil {
			return err
		}
		var o string
		var bound *string
		if err := tx.QueryRow(ctx, `SELECT owner, agent_id::text FROM threads WHERE id = $1`, threadID).Scan(&o, &bound); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if o != owner {
			return fail("FORBIDDEN", "thread belongs to another user")
		}
		if bound != nil && *bound != a.ID {
			return fail("CONFLICT", "thread is bound to another agent")
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE thread_id = $1 AND status IN `+activeStatuses, threadID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			// a run of this thread, owner and key is a replay, not a second run: it is not refused as busy here, it falls through to the
			// replay check by the digest of the whole request (a run created before the raw digest was kept has none)
			var same int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE thread_id = $1 AND owner = $2 AND idempotency_key = $3`, threadID, owner, key).Scan(&same); err != nil {
				return err
			}
			if same == 0 {
				return fail("CONFLICT", "a run is still in progress on this thread")
			}
		}
		return nil
	})
}

// attachImages marks the run's user message, the last new one the thread took, as the one the run's images belong to (D202): its id goes to
// in.ImageMessage and the message gets a note with the name and type of each image (never a byte), which a later run reads as a placeholder.
// The messages the caller gave are not changed. "" when the run has no image or no new user message.
func attachImages(runID string, in *run.Input, fresh []agui.Message) (string, []agui.Message) {
	if len(in.ImageRefs) == 0 {
		return "", fresh
	}
	var notes []agui.HostImage
	viewed := map[string]bool{}
	for _, ref := range in.ImageRefs {
		viewed[ref] = true
	}
	for _, a := range in.Attachments {
		if viewed[a.Ref] {
			notes = append(notes, agui.HostImage{Name: a.Name, MediaType: a.MediaType})
		}
	}
	for i := len(fresh) - 1; i >= 0; i-- {
		if fresh[i].Role != agui.RoleUser {
			continue
		}
		out := append([]agui.Message(nil), fresh...)
		out[i].Host = &agui.HostMeta{Run: runID, Images: notes}
		in.ImageMessage = out[i].ID
		return out[i].ID, out
	}
	return "", fresh
}
