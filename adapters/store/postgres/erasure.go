package postgres

// H6 (docs/adr/h6-erasure-design.md; ADR-0001 D102-D107): the barrier, tombstones, conversation deletion and subject erasure. Everything
// here runs under the erasure database role (idp_host_eraser), never the service role: the purge deletes what the service role may not
// (events, audit rows), and only this role can mark a row erased.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"idp-host/internal/cmiclient"
	"idp-host/internal/credential"
)

// EraserRole is the NOLOGIN group role the erasure login must belong to.
const EraserRole = "idp_host_eraser"

// ErasedMarker replaces a subject where a row has to stay (the owner of a tombstoned run of an erased subject, a tool call's decider).
const ErasedMarker = "[erased]"

// ---- keys -----------------------------------------------------------------------------------------------------------------------------

// ErasureKeys derives the per-tenant keys of the erasure records from one master key (IDP_HOST_ERASURE_KEY): the HMAC that names a subject in
// an erasure record, and the box that seals the subject for the few minutes between the request and the verified erasure. A key per tenant
// means one tenant's records say nothing about another's, and the same subject in two tenants has two unrelated HMACs.
type ErasureKeys struct{ master []byte }

// NewErasureKeys wraps a master key (at least 32 bytes).
func NewErasureKeys(master []byte) (*ErasureKeys, error) {
	if len(master) < 32 {
		return nil, errors.New("the erasure key must be at least 32 bytes")
	}
	return &ErasureKeys{master: append([]byte(nil), master...)}, nil
}

func (k *ErasureKeys) derive(purpose, tenant string) []byte {
	m := hmac.New(sha256.New, k.master)
	m.Write([]byte("idp-host/erasure/v1/" + purpose + "/" + strings.ToLower(tenant)))
	return m.Sum(nil)
}

// SubjectHMAC is how an erasure record names its subject.
func (k *ErasureKeys) SubjectHMAC(tenant, subject string) string {
	m := hmac.New(sha256.New, k.derive("hmac", tenant))
	m.Write([]byte(subject))
	return hex.EncodeToString(m.Sum(nil))
}

func (k *ErasureKeys) box(tenant string) (*credential.Box, error) {
	return credential.NewBox(k.derive("seal", tenant))
}

// ---- types ----------------------------------------------------------------------------------------------------------------------------

// Domain is one domain's result (the shape of idp-cmi's erasure domains).
type Domain struct {
	Status string    `json:"status"` // pending | done | failed
	Rows   int       `json:"rows"`
	At     time.Time `json:"at,omitzero"`
	Error  string    `json:"error,omitempty"`
}

// Erasure is a subject erasure with its progress. It is the retained processing record: the subject is not in it.
type Erasure struct {
	ID           string            `json:"erasureId"`
	Status       string            `json:"status"` // awaiting_approval | pending | verified | failed
	Domains      map[string]Domain `json:"domains"`
	RequestedBy  string            `json:"requestedBy"`
	ApprovedBy   string            `json:"approvedBy,omitempty"`
	ReasonDigest string            `json:"reasonDigest"`
	Attempts     int               `json:"attempts"`
	CreatedAt    time.Time         `json:"createdAt"`
	UpdatedAt    time.Time         `json:"updatedAt"`
}

// The domains of a subject erasure.
const (
	DomainConversations  = "conversations"
	DomainSessions       = "sessions"
	DomainCredentials    = "credentials"
	DomainToolDecisions  = "tool_decisions"
	DomainAccountability = "accountability"
	DomainCMI            = "cmi_redactions"
	DomainVerification   = "verification"
)

var domainOrder = []string{DomainConversations, DomainSessions, DomainCredentials, DomainToolDecisions, DomainAccountability, DomainCMI, DomainVerification}

// Eraser runs the barrier and the purge under the erasure database role.
type Eraser struct {
	Pool *pgxpool.Pool
	Keys *ErasureKeys
	Box  *credential.Box // opens the sealed credentials the revocation needs
	// Redact tells the CMI to redact these package ids and "run:<id>" refs (HOST's own service credential); nil: the outbox keeps the entries.
	Redact func(ctx context.Context, tenant, subject string, packageIDs, runRefs []string) error
	// Revoke revokes a refresh token ("gateway" or "cmi" says at which authorization server); nil: the entries stay.
	Revoke func(ctx context.Context, kind, refreshToken string) error
	Now    func() time.Time
	// Settle is how long after the erasure the CMI is told once more (a memory write that was in flight at the barrier lands after the first
	// redaction); default 60 s. Backoff is the first wait after a failed delivery, doubled each time up to 5 minutes; default 5 s.
	Settle  time.Duration
	Backoff time.Duration
	// MaxAttempts is how many failed verifications an erasure may have before it is terminally failed; default 5 (the other components' number).
	MaxAttempts int
	Log         *slog.Logger
	// Fault is a test hook: asked before each unit of background work (stage "deletion", "erasure" or "delivery") with the tenant it is for; an
	// error makes that unit fail as a real error would.
	Fault func(stage, tenant string) error
}

// OpenEraser connects as the erasure login and verifies that it is not a role that bypasses row-level security.
func OpenEraser(ctx context.Context, url string, box *credential.Box, keys *ErasureKeys) (*Eraser, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	guardDial(&cfg.ConnConfig.Config)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var super, bypass, member bool
	err = pool.QueryRow(ctx, `SELECT rolsuper, rolbypassrls, pg_has_role(current_user, $1, 'USAGE') FROM pg_roles WHERE rolname = current_user`, EraserRole).Scan(&super, &bypass, &member)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("database unreachable or role unknown: %w", err)
	}
	if super || bypass || !member {
		pool.Close()
		return nil, errors.New("the erasure connection must be a member of " + EraserRole + " and neither a superuser nor BYPASSRLS")
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		pool.Close()
		return nil, fmt.Errorf("schema not migrated (run idp-host migrate): %w", err)
	}
	if want := latest(); version != want {
		pool.Close()
		return nil, fmt.Errorf("schema at version %d, binary needs %d (run idp-host migrate)", version, want)
	}
	return &Eraser{Pool: pool, Keys: keys, Box: box, Now: time.Now, Log: slog.Default()}, nil
}

// Close releases the pool.
func (e *Eraser) Close() { e.Pool.Close() }

// EnsureEraserLogin creates or updates a login role that is a member of idp_host_eraser (owner connection).
func EnsureEraserLogin(ctx context.Context, ownerURL, user, password string) error {
	if !identRE.MatchString(user) {
		return errors.New("invalid role name")
	}
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, user).Scan(&exists); err != nil {
		return err
	}
	verb := "CREATE"
	if exists {
		verb = "ALTER"
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`%s ROLE %s LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD '%s'`, verb, user, strings.ReplaceAll(password, "'", "''"))); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, fmt.Sprintf(`GRANT %s TO %s`, EraserRole, user))
	return err
}

func (e *Eraser) fault(stage, tenant string) error {
	if e.Fault == nil {
		return nil
	}
	return e.Fault(stage, tenant)
}

// reservedSubject says why a string cannot be the subject of an erasure (the one rule of all four components): empty after trimming Unicode
// whitespace; exactly "(none)" or "[erased]"; a prefix "erased-" or "deleted-" in any case; a control rune (C0, DEL, C1) or invalid UTF-8; more than
// 512 runes. Such a request is refused (422) before anything is stored,
// so that an erasure never "verifies" against nothing by being asked for a name that no member can have.
func reservedSubject(subject string) string {
	switch {
	case !utf8.ValidString(subject):
		return "subject is not valid UTF-8"
	case strings.TrimSpace(subject) == "":
		return "subject is required"
	case utf8.RuneCountInString(subject) > 512:
		return "subject is at most 512 characters"
	case subject == "(none)" || subject == ErasedMarker || strings.HasPrefix(strings.ToLower(subject), "erased-") || strings.HasPrefix(strings.ToLower(subject), "deleted-"):
		return "subject is a reserved word"
	}
	for _, r := range subject {
		if unicode.IsControl(r) {
			return "subject has control characters"
		}
	}
	return ""
}

func (e *Eraser) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Eraser) log() *slog.Logger {
	if e.Log != nil {
		return e.Log
	}
	return slog.Default()
}

func (e *Eraser) settle() time.Duration {
	if e.Settle > 0 {
		return e.Settle
	}
	return 60 * time.Second
}

func (e *Eraser) maxAttempts() int {
	if e.MaxAttempts > 0 {
		return e.MaxAttempts
	}
	return 5
}

func (e *Eraser) backoff(attempts int) time.Duration {
	d := e.Backoff
	if d <= 0 {
		d = 5 * time.Second
	}
	for i := 1; i < attempts && d < 5*time.Minute; i++ {
		d *= 2
	}
	return min(d, 5*time.Minute)
}

// inTenant runs fn in a transaction bound to the tenant; sweep also lets it see the cross-tenant records of the background work.
func (e *Eraser) inTenant(ctx context.Context, tenant string, fn func(tx pgx.Tx) error) error {
	if tenant == "" {
		return fail("FORBIDDEN", "tenant required")
	}
	return pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (e *Eraser) inSweep(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.role', 'eraser', true)`); err != nil {
			return err
		}
		return fn(tx)
	})
}

// retried runs fn again when PostgreSQL chose it as the victim of a deadlock or a serialization failure: the barrier locks in the order of
// the run lifecycle (thread, then runs by depth), which is the order every other transaction uses, so this is for the rare interleaving.
func retried(fn func() error) error {
	var err error
	for i := 0; i < 6; i++ {
		if err = fn(); err == nil {
			return nil
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || (pg.Code != "40P01" && pg.Code != "40001") {
			return err
		}
		time.Sleep(time.Duration(i*i) * 10 * time.Millisecond)
	}
	return err
}

// ---- the barrier ----------------------------------------------------------------------------------------------------------------------

type scope struct {
	rootThread string // a conversation deletion: the thread and the tree under it
	subject    string // a conversation deletion: its owner, sent to the CMI with the ids
	owner      string // a subject erasure: everything of the subject
}

type barrierResult struct {
	runs    []string
	threads []string
}

// evalCTE is the evaluation runs and everything under them (section 9: accountability records, kept together). It is a recursive CTE named
// evalset(id) to be put after WITH RECURSIVE, with the tenant as $1.
const evalCTE = `evalset AS (SELECT id FROM runs WHERE tenant_id = $1 AND purpose = 'evaluation'
	UNION SELECT r.id FROM runs r JOIN evalset e ON r.parent_run_id = e.id WHERE r.tenant_id = $1)`

const terminalStatuses = `('COMPLETED', 'FAILED', 'CANCELED')`

// treeRuns is the not yet erased runs in scope, with their descendants (parent_run_id), one level of the recursion at a time.
func treeRuns(ctx context.Context, tx pgx.Tx, tenant string, sc scope) ([]string, error) {
	var q string
	var arg string
	if sc.rootThread != "" {
		q, arg = `SELECT id FROM runs WHERE tenant_id = $1 AND thread_id = $2 AND erased_at IS NULL`, sc.rootThread
	} else {
		q, arg = `SELECT id FROM runs WHERE tenant_id = $1 AND owner = $2 AND erased_at IS NULL AND id NOT IN (SELECT id FROM evalset)`, sc.owner
	}
	rows, err := tx.Query(ctx, `WITH RECURSIVE `+evalCTE+`, tree AS (`+q+`
		UNION
		SELECT r.id FROM runs r JOIN tree t ON r.parent_run_id = t.id WHERE r.tenant_id = $1 AND r.erased_at IS NULL AND r.id NOT IN (SELECT id FROM evalset)
	) SELECT id FROM tree`, tenant, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// barrier is the barrier of the design (5.1), in the caller's transaction: it locks the whole run tree, every child and grandchild thread
// with it, in the lifecycle's order; puts every run in a terminal state marked erased with its fencing epoch raised, its lease and its sealed
// credentials gone; rejects the confirmations still waiting; writes the thread tombstones; and queues, in the same transaction, what the CMI
// and (for a subject erasure) the authorization server are to be told. Nothing here deletes content: the purge follows.
//
// After it commits, the service role cannot see the runs and threads at all (the restrictive policy), a worker's write fails its
// fencing (owned finds no such run), a claim never finds the run, and a confirmation or a cancel finds no row to lock.
func (e *Eraser) barrier(ctx context.Context, tx pgx.Tx, tenant string, sc scope, kind, by string) (*barrierResult, error) {
	erased := kind == "erased"
	res := &barrierResult{}
	lockedRun := map[string]bool{}
	lockedThread := map[string]bool{}
	lockThreads := func(ids []string) error {
		var fresh []string
		for _, id := range ids {
			if !lockedThread[id] {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT id FROM threads WHERE tenant_id = $1 AND id = ANY($2) AND erased_at IS NULL ORDER BY id FOR UPDATE`, tenant, fresh)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			lockedThread[id] = true
			res.threads = append(res.threads, id)
		}
		return rows.Err()
	}
	// the threads first (a create locks its thread before it inserts its run), then the runs by depth (a run's parent before it), then the
	// threads the runs name
	if sc.rootThread != "" {
		if err := lockThreads([]string{sc.rootThread}); err != nil {
			return nil, err
		}
	} else {
		rows, err := tx.Query(ctx, `WITH RECURSIVE `+evalCTE+` SELECT id FROM threads WHERE tenant_id = $1 AND owner = $2 AND erased_at IS NULL
			AND id NOT IN (SELECT thread_id FROM runs WHERE tenant_id = $1 AND id IN (SELECT id FROM evalset)) ORDER BY id`, tenant, sc.owner)
		if err != nil {
			return nil, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if err := lockThreads(ids); err != nil {
			return nil, err
		}
	}
	for i := 0; i < 10; i++ { // a child created while the barrier waited for a lock is found by the next round; creating one needs its parent's lock
		cand, err := treeRuns(ctx, tx, tenant, sc)
		if err != nil {
			return nil, err
		}
		var fresh []string
		for _, id := range cand {
			if !lockedRun[id] {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) == 0 {
			break
		}
		rows, err := tx.Query(ctx, `SELECT id, thread_id FROM runs WHERE tenant_id = $1 AND id = ANY($2) AND erased_at IS NULL ORDER BY depth, id FOR UPDATE`, tenant, fresh)
		if err != nil {
			return nil, err
		}
		var tids []string
		for rows.Next() {
			var id, th string
			if err := rows.Scan(&id, &th); err != nil {
				rows.Close()
				return nil, err
			}
			lockedRun[id] = true
			res.runs = append(res.runs, id)
			tids = append(tids, th)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if err := lockThreads(tids); err != nil {
			return nil, err
		}
	}
	if len(res.runs) == 0 && len(res.threads) == 0 {
		return res, nil
	}

	// what the CMI and the authorization server are to be told, collected before anything is cleared
	pk, err := packageIDsOf(ctx, tx, tenant, res.runs)
	if err != nil {
		return nil, err
	}
	var refs []string
	for _, id := range res.runs {
		refs = append(refs, "run:"+id)
	}
	subj := sc.subject // one batch, one subject: a deletion has the thread's owner, an erasure the erased subject
	if sc.owner != "" {
		subj = sc.owner
	}
	source := "deletion"
	if erased {
		source = "erasure"
	}
	if erased {
		// the gateway that issued a credential is the one its release names; the token is revoked there and nowhere else
		rows, err := tx.Query(ctx, `SELECT r.credential_refresh, r.cmi_credential, coalesce(ar.document::jsonb #>> '{definition,tools,gateway}', '')
			FROM runs r LEFT JOIN agent_releases ar ON ar.id = r.release_id
			WHERE r.tenant_id = $1 AND r.id = ANY($2) AND (r.credential_refresh IS NOT NULL OR r.cmi_credential IS NOT NULL)`, tenant, res.runs)
		if err != nil {
			return nil, err
		}
		type sealedToken struct {
			kind   string
			sealed []byte
		}
		var tokens []sealedToken
		for rows.Next() {
			var gw, cmi []byte
			var gwName string
			if err := rows.Scan(&gw, &cmi, &gwName); err != nil {
				rows.Close()
				return nil, err
			}
			if len(gw) > 0 {
				tokens = append(tokens, sealedToken{"gateway:" + gwName, gw})
			}
			if len(cmi) > 0 {
				tokens = append(tokens, sealedToken{"cmi", cmi})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, t := range tokens {
			if _, err := tx.Exec(ctx, `INSERT INTO cmi_redaction_outbox (tenant_id, kind, source_kind, source_id, token_kind, sealed) VALUES ($1, 'revoke', $2, $3, $4, $5)`, tenant, source, by, t.kind, t.sealed); err != nil {
				return nil, err
			}
		}
	}
	now := e.now()
	all := append(append([]string{}, pk...), refs...)
	if e.Redact == nil {
		all = nil // no CMI is configured: there are no packages or memories of this HOST in it to redact
	}
	for i := 0; i < len(all); i += cmiclient.MaxRedactionIDs {
		end := min(i+cmiclient.MaxRedactionIDs, len(all))
		var cp, cr []string
		for _, id := range all[i:end] {
			if strings.HasPrefix(id, "run:") {
				cr = append(cr, id)
			} else {
				cp = append(cp, id)
			}
		}
		// twice: at once, and again after the settling delay, for a memory write that was in flight when the barrier landed
		for _, nb := range []time.Time{now, now.Add(e.settle())} {
			if _, err := tx.Exec(ctx, `INSERT INTO cmi_redaction_outbox (tenant_id, kind, source_kind, source_id, package_ids, run_refs, not_before, subject) VALUES ($1, 'cmi', $2, $3, $4, $5, $6, $7)`,
				tenant, source, by, nz(cp), nz(cr), nb, subj); err != nil {
				return nil, err
			}
		}
	}

	marker := any(nil)
	if erased {
		marker = ErasedMarker
	}
	if len(res.runs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE tool_calls SET state = 'REJECTED', decided_by = coalesce($3, 'cancel'), decided_at = $4, finished_at = coalesce(finished_at, $4)
			WHERE tenant_id = $1 AND run_id = ANY($2) AND state = 'PENDING_CONFIRMATION'`, tenant, res.runs, marker, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE runs SET
			status = CASE WHEN status IN `+terminalStatuses+` THEN status ELSE 'CANCELED' END,
			failure_code = CASE WHEN status IN `+terminalStatuses+` THEN failure_code ELSE 'ERASED' END,
			failure_message = NULL, finished_at = coalesce(finished_at, $3),
			fencing_epoch = fencing_epoch + 1, lease_owner = NULL, lease_until = NULL, cancel_requested = false,
			wait_until = NULL, `+purgeSealed+`,
			input = NULL, idempotency_key = NULL, request_sha256 = NULL, request_raw_sha256 = NULL, trace_id = NULL, traceparent = NULL, execution_ref = NULL, context_package_id = NULL,
			owner = CASE WHEN $4 THEN $5 ELSE owner END,
			erased_at = $3, erased_kind = $6, erased_by = $7
			WHERE tenant_id = $1 AND id = ANY($2)`, tenant, res.runs, now, erased, ErasedMarker, kind, by); err != nil {
			return nil, err
		}
	}
	if len(res.threads) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE threads SET erased_at = $3, erased_kind = $4, erased_by = $5, owner = CASE WHEN $6 THEN $7 ELSE owner END, session_id = NULL, agent_id = NULL, message_seq = 0
			WHERE tenant_id = $1 AND id = ANY($2)`, tenant, res.threads, now, kind, by, erased, ErasedMarker); err != nil {
			return nil, err
		}
	}
	return res, nil
}

const uuidPattern = `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`

// packageIDsOf collects every CMI package id of the runs from their events (the first resolve, the knowledge tools' packages, the refresh
// packages) and from the run row.
func packageIDsOf(ctx context.Context, tx pgx.Tx, tenant string, runs []string) ([]string, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT v FROM (
		SELECT x.v FROM run_events e CROSS JOIN LATERAL (VALUES (e.payload->'value'->>'packageId'), (e.payload->'value'->>'refreshedPackageId')) AS x(v)
		WHERE e.tenant_id = $1 AND e.run_id = ANY($2) AND e.type = 'CUSTOM'
		UNION ALL SELECT context_package_id FROM runs WHERE tenant_id = $1 AND id = ANY($2)
	) s WHERE v ~ $3 ORDER BY v`, tenant, runs, uuidPattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// purge deletes the content of the threads and runs a deletion or an erasure tombstoned (erased_by): the messages, the events, the tool
// calls and their results, the messages the member sent to a run in progress, the sources, the refreshed surfaces, and the citation counter of the
// thread. run_steps stay (the usage tombstone: no content, and the tenant's daily budget must not be refundable by deleting a conversation). It returns
// the rows deleted and is safe to repeat.
func (e *Eraser) purge(ctx context.Context, tx pgx.Tx, tenant, by string) (int, error) {
	total := 0
	threads := `(SELECT id FROM threads WHERE tenant_id = $1 AND erased_by = $2)`
	runs := `(SELECT id FROM runs WHERE tenant_id = $1 AND erased_by = $2)`
	for _, q := range []string{
		`DELETE FROM thread_messages WHERE tenant_id = $1 AND thread_id IN ` + threads,
		`DELETE FROM run_events WHERE tenant_id = $1 AND run_id IN ` + runs,
		`DELETE FROM tool_calls WHERE tenant_id = $1 AND run_id IN ` + runs,
		`DELETE FROM run_messages WHERE tenant_id = $1 AND run_id IN ` + runs, // D405: what the member said to a run in progress, delivered or not
		`DELETE FROM run_sources WHERE tenant_id = $1 AND run_id IN ` + runs,
		`DELETE FROM surface_refreshes WHERE tenant_id = $1 AND run_id IN ` + runs, // D318: the refreshed data of a surface, and what the member set
		`DELETE FROM citation_known WHERE tenant_id = $1 AND thread_id IN ` + threads,
		`DELETE FROM citation_counters WHERE tenant_id = $1 AND thread_id IN ` + threads,
	} {
		tag, err := tx.Exec(ctx, q, tenant, by)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
	}
	_, err := tx.Exec(ctx, `UPDATE threads SET purged_at = $3 WHERE tenant_id = $1 AND erased_by = $2 AND purged_at IS NULL`, tenant, by, e.now())
	return total, err
}

// ---- A. conversation deletion ---------------------------------------------------------------------------------------------------------

// DeleteThread deletes the member's conversation (DELETE /v1/threads/{id}): the barrier over the whole tree, then the purge, and 204. A thread
// that is not there, is another member's, is another tenant's or is the thread of a sub-agent run is the same NOT_FOUND; a thread this
// member has already deleted is a success (the purge is made again if it was not finished).
func (e *Eraser) DeleteThread(ctx context.Context, tenant, owner, threadID string) error {
	if owner == "" || owner == ErasedMarker {
		return fail("NOT_FOUND", "thread not found")
	}
	var delID string
	err := retried(func() error {
		delID = ""
		return e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
			var o, kind *string
			var by *string
			err := tx.QueryRow(ctx, `SELECT owner, erased_kind, erased_by::text FROM threads WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, threadID).Scan(&o, &kind, &by)
			// a thread erased with its subject is a 404 for everyone (its owner is no longer known, and an answer that differed would tell any member
			// that the id belonged to an erased subject); only the owner's own deleted thread is a success when asked again
			if errors.Is(err, pgx.ErrNoRows) || err == nil && (*o != owner || kind != nil && *kind != "deleted") {
				return fail("NOT_FOUND", "thread not found")
			}
			if err != nil {
				return err
			}
			if kind != nil { // deleted by this member before: only the purge may be left to do
				delID = *by
				return nil
			}
			var child bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE tenant_id = $1 AND thread_id = $2 AND parent_run_id IS NOT NULL)`, tenant, threadID).Scan(&child); err != nil {
				return err
			}
			if child {
				return fail("NOT_FOUND", "thread not found") // the thread of a sub-agent run goes with its parent's
			}
			var evaluation bool // evaluation runs are accountability records (section 9), not conversations
			if err := tx.QueryRow(ctx, `WITH RECURSIVE `+evalCTE+` SELECT EXISTS (SELECT 1 FROM runs WHERE tenant_id = $1 AND thread_id = $2 AND id IN (SELECT id FROM evalset))`, tenant, threadID).Scan(&evaluation); err != nil {
				return err
			}
			if evaluation {
				return fail("NOT_FOUND", "thread not found")
			}
			delID = NewUUID()
			var hm any
			if e.Keys != nil {
				hm = e.Keys.SubjectHMAC(tenant, owner)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO thread_deletions (id, tenant_id, thread_id, owner_hmac, status) VALUES ($1, $2, $3, $4, 'purging')`, delID, tenant, threadID, hm); err != nil {
				return err
			}
			_, err = e.barrier(ctx, tx, tenant, scope{rootThread: threadID, subject: owner}, "deleted", delID)
			return err
		})
	})
	if err != nil {
		return err
	}
	if delID == "" {
		return nil
	}
	return e.finishDeletion(ctx, tenant, delID)
}

func (e *Eraser) finishDeletion(ctx context.Context, tenant, delID string) error {
	return retried(func() error {
		return e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
			if _, err := e.purge(ctx, tx, tenant, delID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE thread_deletions SET status = 'done', done_at = $2, lease_until = NULL WHERE id = $1 AND status <> 'done'`, delID, e.now())
			return err
		})
	})
}

// ---- B. subject erasure ---------------------------------------------------------------------------------------------------------------

const erasureCols = `id::text, status, domains, requested_by, coalesce(approved_by, ''), reason_digest, attempts, created_at, updated_at`

func scanErasure(row pgx.Row) (*Erasure, error) {
	var er Erasure
	var dom []byte
	if err := row.Scan(&er.ID, &er.Status, &dom, &er.RequestedBy, &er.ApprovedBy, &er.ReasonDigest, &er.Attempts, &er.CreatedAt, &er.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fail("NOT_FOUND", "erasure not found")
		}
		return nil, err
	}
	er.Domains = map[string]Domain{}
	_ = json.Unmarshal(dom, &er.Domains)
	return &er, nil
}

// RequestErasure files an erasure of the subject's content (POST /api/v1/erasures). It is idempotent per (tenant, subject), through the
// unique index, and per Idempotency-Key: a request for a subject that has an erasure in flight or verified returns that one (created is
// false), even if nothing of the subject is left (there is no 404 for "nothing to erase"). The erasure waits for another eraser's approval.
// An eraser cannot erase themselves.
func (e *Eraser) RequestErasure(ctx context.Context, tenant, requester, subject, reason, key string) (*Erasure, bool, error) {
	if e.Keys == nil {
		return nil, false, fail("UNAVAILABLE", "erasure is not configured (the erasure key is missing)")
	}
	if why := reservedSubject(subject); why != "" {
		return nil, false, fail("INVALID", "%s", why)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 2000 {
		return nil, false, fail("INVALID", "reason is required (at most 2000 characters)")
	}
	if key == "" || len(key) > 128 {
		return nil, false, fail("INVALID", "Idempotency-Key is required (at most 128 characters)")
	}
	if subject == requester {
		return nil, false, fail("CONFLICT", "an eraser cannot erase themselves")
	}
	box, err := e.Keys.box(tenant)
	if err != nil {
		return nil, false, err
	}
	sealed, err := box.Seal([]byte(subject))
	if err != nil {
		return nil, false, err
	}
	hm := e.Keys.SubjectHMAC(tenant, subject)
	sum := sha256.Sum256([]byte(reason))
	var out *Erasure
	created := false
	for i := 0; i < 3; i++ {
		err = e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
			var storedHM string
			err := tx.QueryRow(ctx, `SELECT subject_hmac FROM erasures WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key).Scan(&storedHM)
			if err == nil {
				if storedHM != hm {
					return fail("CONFLICT", "Idempotency-Key was used for another request")
				}
				out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key))
				return err
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE tenant_id = $1 AND subject_hmac = $2 AND status IN ('awaiting_approval', 'pending', 'verified')`, tenant, hm))
			if err == nil {
				return nil
			}
			if se := new(Error); !errors.As(err, &se) {
				return err
			}
			id := NewUUID()
			if _, err := tx.Exec(ctx, `INSERT INTO erasures (id, tenant_id, subject_hmac, subject_sealed, reason_digest, requested_by, idempotency_key, status, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'awaiting_approval', $8, $8)`, id, tenant, hm, sealed, hex.EncodeToString(sum[:]), requester, key, e.now()); err != nil {
				if isUniqueViolation(err) {
					return errRetry
				}
				return err
			}
			if err := Audit(ctx, tx, tenant, requester, "erasure.request", id, nil); err != nil {
				return err
			}
			created = true
			out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
			return err
		})
		if !errors.Is(err, errRetry) {
			break
		}
	}
	if err != nil {
		return nil, false, err
	}
	return out, created, nil
}

// ApproveErasure is the second eraser's approval (POST /api/v1/erasures/{id}/approve): the requester cannot approve their own request. The
// repeated approval of an erasure that is already approved returns it.
func (e *Eraser) ApproveErasure(ctx context.Context, tenant, approver, id string) (*Erasure, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "erasure not found")
	}
	var out *Erasure
	err := e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		var status, requester string
		var sealed []byte
		err := tx.QueryRow(ctx, `SELECT status, requested_by, subject_sealed FROM erasures WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, id).Scan(&status, &requester, &sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail("NOT_FOUND", "erasure not found")
		}
		if err != nil {
			return err
		}
		if status == "awaiting_approval" {
			if approver == requester {
				return fail("CONFLICT", "another eraser must approve this erasure")
			}
			if sealed != nil && e.Keys != nil {
				box, err := e.Keys.box(tenant)
				if err != nil {
					return err
				}
				if plain, err := box.Open(sealed); err == nil && string(plain) == approver {
					return fail("CONFLICT", "an eraser cannot approve the erasure of themselves")
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE erasures SET status = 'pending', approved_by = $3, approved_at = $4, updated_at = $4 WHERE tenant_id = $1 AND id = $2`, tenant, id, approver, e.now()); err != nil {
				return err
			}
			if err := Audit(ctx, tx, tenant, approver, "erasure.approve", id, nil); err != nil {
				return err
			}
		}
		out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE id = $1`, id))
		return err
	})
	return out, err
}

// GetErasure reports an erasure (another tenant's is NOT_FOUND).
func (e *Eraser) GetErasure(ctx context.Context, tenant, id string) (*Erasure, error) {
	if !IsUUID(id) {
		return nil, fail("NOT_FOUND", "erasure not found")
	}
	var out *Erasure
	err := e.inTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		out, err = scanErasure(tx.QueryRow(ctx, `SELECT `+erasureCols+` FROM erasures WHERE tenant_id = $1 AND id = $2`, tenant, id))
		return err
	})
	return out, err
}

func domainSig(d map[string]Domain) string {
	var b strings.Builder
	for _, k := range domainOrder {
		fmt.Fprintf(&b, "%s=%s/%d;", k, d[k].Status, d[k].Rows)
	}
	return b.String()
}

// advance does the work of an approved erasure, every step safe to repeat: the barrier over what the subject owns (again: a conversation
// created since is caught), the purge, the sessions, the decisions, the free text of the accountability records, then the state of what is
// delivered to others (the CMI, the authorization server), and, when all of it is done, the verification scan. It reports whether anything
// changed.
func (e *Eraser) advance(ctx context.Context, tenant, id string) (bool, error) {
	var sealed []byte
	var status string
	var domJSON []byte
	if err := e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status, subject_sealed, domains FROM erasures WHERE tenant_id = $1 AND id = $2`, tenant, id).Scan(&status, &sealed, &domJSON)
	}); err != nil {
		return false, err
	}
	if status != "pending" {
		return false, nil
	}
	if sealed == nil || e.Keys == nil {
		return false, errors.New("the subject of the erasure is not available")
	}
	box, err := e.Keys.box(tenant)
	if err != nil {
		return false, err
	}
	plain, err := box.Open(sealed)
	if err != nil {
		return false, errors.New("the subject of the erasure cannot be opened")
	}
	subject := string(plain)
	before := map[string]Domain{}
	_ = json.Unmarshal(domJSON, &before)
	now := e.now()
	doms := map[string]Domain{}
	set := func(name, st string, rows int, msg string) {
		d := Domain{Status: st, Rows: rows, Error: msg}
		if st == "done" {
			d.At = now
			if old, ok := before[name]; ok && old.Status == "done" {
				d.At = old.At
			}
		}
		doms[name] = d
	}

	var tombstoned *barrierResult
	if err := retried(func() error {
		return e.inTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
			tombstoned, err = e.barrier(ctx, tx, tenant, scope{owner: subject}, "erased", id)
			return err
		})
	}); err != nil {
		return false, err
	}
	var purged, sessions, decisions, scrubbed, renamed int
	if err := retried(func() error {
		return e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
			var err error
			if purged, err = e.purge(ctx, tx, tenant, id); err != nil {
				return err
			}
			if renamed, err = e.unnameDeleted(ctx, tx, tenant, subject); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE threads SET session_id = NULL WHERE tenant_id = $1 AND session_id IN (SELECT id FROM sessions WHERE tenant_id = $1 AND owner = $2)`, tenant, subject)
			if err != nil {
				return err
			}
			if tag, err = tx.Exec(ctx, `DELETE FROM sessions WHERE tenant_id = $1 AND owner = $2`, tenant, subject); err != nil {
				return err
			}
			sessions = int(tag.RowsAffected())
			if tag, err = tx.Exec(ctx, `UPDATE tool_calls SET decided_by = $3 WHERE tenant_id = $1 AND decided_by = $2`, tenant, subject, ErasedMarker); err != nil {
				return err
			}
			decisions = int(tag.RowsAffected())
			// the accountability records are kept (who created, approved, rejected, evaluated); only the free text of this subject's entries goes
			for _, q := range []string{
				`UPDATE audit_events SET detail = jsonb_set(detail, '{reason}', to_jsonb($3::text)) WHERE tenant_id = $1 AND subject = $2 AND action IN ('release.reject', 'skill-release.reject') AND detail ? 'reason' AND detail->>'reason' <> $3`,
				`UPDATE audit_events SET detail = jsonb_build_object('scrubbed', true) WHERE tenant_id = $1 AND subject = $2 AND action = 'policy.set' AND detail IS DISTINCT FROM jsonb_build_object('scrubbed', true) AND $3 <> ''`,
				`UPDATE evaluations SET results = (SELECT coalesce(jsonb_agg(elem - 'reason'), '[]'::jsonb) FROM jsonb_array_elements(results) AS elem) WHERE tenant_id = $1 AND created_by = $2 AND results::text LIKE '%"reason"%' AND $3 <> ''`,
			} {
				tag, err := tx.Exec(ctx, q, tenant, subject, ErasedMarker)
				if err != nil {
					return err
				}
				scrubbed += int(tag.RowsAffected())
			}
			return nil
		})
	}); err != nil {
		return false, err
	}
	rows := purged + renamed + len(tombstoned.runs) + len(tombstoned.threads)
	set(DomainConversations, "done", rows, "")
	set(DomainSessions, "done", sessions, "")
	set(DomainToolDecisions, "done", decisions, "")
	set(DomainAccountability, "done", scrubbed, "")

	// what others are to be told
	var cmiOpen, revokeOpen, cmiAll, revokeAll int
	if err := e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE kind = 'cmi' AND done_at IS NULL), count(*) FILTER (WHERE kind = 'revoke' AND done_at IS NULL),
			count(*) FILTER (WHERE kind = 'cmi'), count(*) FILTER (WHERE kind = 'revoke') FROM cmi_redaction_outbox WHERE tenant_id = $1 AND source_kind = 'erasure' AND source_id = $2`, tenant, id).Scan(&cmiOpen, &revokeOpen, &cmiAll, &revokeAll)
	}); err != nil {
		return false, err
	}
	stateOf := func(open int) string {
		if open > 0 {
			return "pending"
		}
		return "done"
	}
	if e.Redact == nil {
		set(DomainCMI, "done", 0, "no CMI configured")
	} else {
		set(DomainCMI, stateOf(cmiOpen), cmiAll, "")
	}
	set(DomainCredentials, stateOf(revokeOpen), revokeAll, "")

	finalStatus := "pending"
	failedAttempt := false
	allDone := true
	for _, k := range domainOrder[:len(domainOrder)-1] {
		if doms[k].Status != "done" {
			allDone = false
		}
	}
	if allDone {
		leaks, err := e.verify(ctx, tenant, id, subject)
		for try := 0; err == nil && len(leaks) > 0 && try < 3; try++ {
			// a conversation the subject deleted between the cleanup and the scan names them for a moment: clean once more, look again
			if err = retried(func() error {
				return e.inTenant(ctx, tenant, func(tx pgx.Tx) error { _, err := e.unnameDeleted(ctx, tx, tenant, subject); return err })
			}); err == nil {
				leaks, err = e.verify(ctx, tenant, id, subject)
			}
		}
		switch {
		case err != nil:
			return false, err
		case len(leaks) > 0:
			// a failed attempt, not (yet) a terminal failure: the reasons stay on the erasure, the erasure stays pending and is tried again after a
			// backoff (a conversation made by a subject who is still active, a table the erasure role cannot read after a grant mistake: both can be
			// put right); the maximum of attempts makes it terminal below
			set(DomainVerification, "pending", len(leaks), "the scan found the subject's data in: "+strings.Join(leaks, ", "))
			failedAttempt = true
		default:
			set(DomainVerification, "done", 0, "")
			finalStatus = "verified"
		}
	} else {
		set(DomainVerification, "pending", 0, "")
	}
	changed := domainSig(doms) != domainSig(before) || finalStatus != "pending" || failedAttempt || rows > 0 || sessions > 0 || decisions > 0 || scrubbed > 0
	err = e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		// the attempts are counted from the database's value, in the transaction that writes the outcome (two replicas cannot both count the same one)
		var attempts int
		var cur string
		if err := tx.QueryRow(ctx, `SELECT attempts, status FROM erasures WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, id).Scan(&attempts, &cur); err != nil {
			return err
		}
		if cur != "pending" {
			return nil
		}
		status, lease := finalStatus, any(nil)
		if failedAttempt {
			attempts++
			if attempts >= e.maxAttempts() {
				status = "failed"
				d := doms[DomainVerification]
				d.Status = "failed"
				doms[DomainVerification] = d
			} else {
				lease = now.Add(e.backoff(attempts))
			}
		}
		raw, _ := json.Marshal(doms)
		_, err := tx.Exec(ctx, `UPDATE erasures SET domains = $3, status = $4, attempts = $5, updated_at = $6,
			verified_at = CASE WHEN $4 = 'verified' THEN $6 ELSE verified_at END,
			subject_sealed = CASE WHEN $4 IN ('verified', 'failed') THEN NULL ELSE subject_sealed END, lease_until = $7
			WHERE tenant_id = $1 AND id = $2 AND status = 'pending'`, tenant, id, raw, status, attempts, now, lease)
		return err
	})
	return changed, err
}

// unnameDeleted replaces the subject on the tombstones of conversations they deleted themselves (those keep the owner so that the owner is told
// 410 and a repeated delete is a success): once the subject is erased nothing may name them.
func (e *Eraser) unnameDeleted(ctx context.Context, tx pgx.Tx, tenant, subject string) (int, error) {
	n := 0
	for _, tb := range []string{"threads", "runs"} {
		tag, err := tx.Exec(ctx, `UPDATE `+tb+` SET owner = $3 WHERE tenant_id = $1 AND owner = $2 AND erased_kind = 'deleted'`, tenant, subject, ErasedMarker)
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}

// declared are the tables the verification leaves out, because they are records that are kept on purpose: the administrative
// accountability records (section 9: authorship, approval, evaluation, audit, with a retention period) and the erasure's own records.
var declared = map[string]bool{
	"agents": true, "agent_releases": true, "skills": true, "skill_releases": true, "tenant_policies": true, "evaluations": true, "audit_events": true,
	"erasures": true, "thread_deletions": true, "cmi_redaction_outbox": true, "schema_migrations": true, "tenants": true,
}

// keyColumns are the columns of a tombstone that stay: its ids (burnt for ever) and the usage row's run id. A table without an entry is scanned whole:
// nothing of a surface_refreshes row, say, outlives its run (D318).
var keyColumns = map[string][]string{"runs": {"id", "thread_id", "parent_run_id"}, "threads": {"id"}, "run_steps": {"run_id"}}

// verify scans every table of the schema, except the declared ones, for the subject's id and for the ids of the runs and threads this
// erasure tombstoned, outside the key columns of the tombstones. It returns the names of the tables that still hold something.
// Evaluation runs are out of it (section 9): they are recorded in the accountability records.
func (e *Eraser) verify(ctx context.Context, tenant, id, subject string) ([]string, error) {
	var leaks []string
	err := e.inTenant(ctx, tenant, func(tx pgx.Tx) error {
		var ids []string
		rows, err := tx.Query(ctx, `SELECT id FROM runs WHERE tenant_id = $1 AND erased_by = $2 UNION SELECT id FROM threads WHERE tenant_id = $1 AND erased_by = $2`, tenant, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		needles := verifyNeedles(subject, ids)
		// every ordinary table of the schema from the catalogue (information_schema shows only what the role may use, so a new table without a grant
		// would be skipped without a word)
		trows, err := tx.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p') ORDER BY 1`)
		if err != nil {
			return err
		}
		var tables []string
		for trows.Next() {
			var t string
			if err := trows.Scan(&t); err != nil {
				trows.Close()
				return err
			}
			if !declared[t] {
				tables = append(tables, t)
			}
		}
		trows.Close()
		if err := trows.Err(); err != nil {
			return err
		}
		sort.Strings(tables)
		for _, t := range tables {
			filter := ``
			ev := `SELECT id FROM evalset`
			evThreads := `SELECT thread_id FROM runs WHERE id IN (SELECT id FROM evalset)`
			switch t { // the evaluation runs, and what hangs on them, are accountability records
			case "runs":
				filter = ` AND t.id NOT IN (` + ev + `)`
			case "threads", "thread_messages", "citation_counters", "citation_known":
				col := "thread_id"
				if t == "threads" {
					col = "id"
				}
				filter = ` AND t.` + col + ` NOT IN (` + evThreads + `)`
			case "run_events", "tool_calls", "run_sources", "run_steps":
				filter = ` AND t.run_id NOT IN (` + ev + `)`
			}
			var readable bool
			if err := tx.QueryRow(ctx, `SELECT has_table_privilege(current_user, $1, 'SELECT')`, pgx.Identifier{t}.Sanitize()).Scan(&readable); err != nil {
				return err
			}
			if !readable {
				leaks = append(leaks, t+" (not readable by the erasure role: grant it SELECT, or declare it)")
				continue
			}
			keys := keyColumns[t]
			if keys == nil {
				keys = []string{}
			}
			var n int
			if err := tx.QueryRow(ctx, fmt.Sprintf(`WITH RECURSIVE `+evalCTE+` SELECT count(*) FROM %s t WHERE EXISTS (SELECT 1 FROM unnest($2::text[]) AS n WHERE strpos((to_jsonb(t) - $3::text[])::text, n) > 0)`+filter, pgx.Identifier{t}.Sanitize()), tenant, needles, keys).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				leaks = append(leaks, t)
			}
		}
		return nil
	})
	return leaks, err
}

// ---- the background work --------------------------------------------------------------------------------------------------------------

// Sweep does one pass of the background work and returns how many items it handled: the purges a conversation deletion left (a crash between
// the barrier and the purge), the approved erasures, and the due entries of the outbox. A lease on each item keeps replicas from doing the
// same one; a lease that runs out (a crash) hands the item to the next sweep.
func (e *Eraser) Sweep(ctx context.Context) (int, error) {
	n := 0
	type item struct{ tenant, id, thread string }
	claim := func(q string, args ...any) ([]item, error) {
		var out []item
		err := e.inSweep(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, q, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var it item
				if err := rows.Scan(&it.tenant, &it.id, &it.thread); err != nil {
					return err
				}
				out = append(out, it)
			}
			return rows.Err()
		})
		return out, err
	}
	now := e.now()
	lease := now.Add(2 * time.Minute)
	deletions, err := claim(`UPDATE thread_deletions SET lease_until = $2 WHERE id IN (SELECT id FROM thread_deletions WHERE status = 'purging' AND (lease_until IS NULL OR lease_until < $1)
		ORDER BY created_at LIMIT 20 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id::text, thread_id`, now, lease)
	if err != nil {
		return n, err
	}
	for _, d := range deletions {
		if err := e.fault("deletion", d.tenant); err != nil {
			e.log().Warn("a conversation purge failed and will be retried", "error", err.Error())
			continue
		}
		if err := e.finishDeletion(ctx, d.tenant, d.id); err != nil {
			e.log().Warn("a conversation purge failed and will be retried", "error", err)
			continue
		}
		n++
	}
	erasures, err := claim(`UPDATE erasures SET lease_until = $2 WHERE id IN (SELECT id FROM erasures WHERE status = 'pending' AND (lease_until IS NULL OR lease_until < $1)
		ORDER BY updated_at LIMIT 10 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id::text, ''`, now, lease)
	if err != nil {
		return n, err
	}
	for _, x := range erasures {
		if err := e.fault("erasure", x.tenant); err != nil {
			e.log().Warn("an erasure step failed and will be retried", "error", err.Error())
			continue
		}
		changed, err := e.advance(ctx, x.tenant, x.id)
		if err != nil {
			e.log().Warn("an erasure step failed and will be retried", "error", err)
			continue
		}
		if changed {
			n++
		}
	}
	d, err := e.deliver(ctx)
	return n + d, err
}

type outboxItem struct {
	id        int64
	tenant    string
	kind      string
	pk, refs  []string
	subject   string
	tokenKind string
	sealed    []byte
	attempts  int
}

// deliver sends the due entries of the outbox: redactions to the CMI, revocations to the authorization server. A failure is recorded and the
// entry is tried again after a growing wait; a success scrubs the entry (the ids and the sealed token are removed).
func (e *Eraser) deliver(ctx context.Context) (int, error) {
	now := e.now()
	var items []outboxItem
	err := e.inSweep(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE cmi_redaction_outbox SET lease_until = $2 WHERE id IN (SELECT id FROM cmi_redaction_outbox WHERE done_at IS NULL AND not_before <= $1
			AND (lease_until IS NULL OR lease_until < $1) ORDER BY id LIMIT 20 FOR UPDATE SKIP LOCKED)
			RETURNING id, tenant_id::text, kind, package_ids, run_refs, coalesce(subject, ''), coalesce(token_kind, ''), sealed, attempts`, now, now.Add(2*time.Minute))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it outboxItem
			if err := rows.Scan(&it.id, &it.tenant, &it.kind, &it.pk, &it.refs, &it.subject, &it.tokenKind, &it.sealed, &it.attempts); err != nil {
				return err
			}
			items = append(items, it)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, it := range items {
		derr := e.fault("delivery", it.tenant)
		if derr == nil {
			derr = e.deliverOne(ctx, it)
		}
		attempts := it.attempts + 1
		err := e.inTenant(ctx, it.tenant, func(tx pgx.Tx) error {
			if derr == nil {
				_, err := tx.Exec(ctx, `UPDATE cmi_redaction_outbox SET done_at = $3, attempts = $4, lease_until = NULL, package_ids = '{}', run_refs = '{}', subject = NULL, sealed = NULL WHERE tenant_id = $1 AND id = $2`, it.tenant, it.id, e.now(), attempts)
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE cmi_redaction_outbox SET attempts = $3, lease_until = NULL, not_before = $4 WHERE tenant_id = $1 AND id = $2`, it.tenant, it.id, attempts, e.now().Add(e.backoff(attempts)))
			return err
		})
		if err != nil { // a unit that cannot even record its outcome must not stop the others
			e.log().Warn("an outbox entry could not be updated and will be retried", "error", err.Error())
			continue
		}
		if derr != nil {
			e.log().Warn("an erasure delivery failed and will be retried", "kind", it.kind, "attempt", attempts, "error", derr.Error())
		}
		n++
	}
	return n, nil
}

func (e *Eraser) deliverOne(ctx context.Context, it outboxItem) error {
	switch it.kind {
	case "cmi":
		if e.Redact == nil {
			return errors.New("no CMI is configured")
		}
		return e.Redact(ctx, it.tenant, it.subject, it.pk, it.refs)
	case "revoke":
		if e.Revoke == nil {
			return errors.New("no revocation is configured")
		}
		if e.Box == nil {
			return errors.New("no credential key is configured")
		}
		plain, err := e.Box.Open(it.sealed)
		if err != nil {
			return nil // sealed with a key that is gone: there is nothing the HOST can revoke
		}
		token := string(plain)
		if it.tokenKind == "cmi" { // the sealed document of the member's CMI credential: {"a": access, "r": refresh, "e": expiry}
			var d struct {
				R string `json:"r"`
			}
			if json.Unmarshal(plain, &d) != nil {
				return nil
			}
			token = d.R
		}
		if token == "" {
			return nil // a credential without a refresh token: nothing to revoke
		}
		return e.Revoke(ctx, it.tokenKind, token)
	}
	return nil
}

// Run sweeps every interval until ctx ends.
func (e *Eraser) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 2 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := e.Sweep(ctx); err != nil && ctx.Err() == nil {
			e.log().Warn("the erasure sweep failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- what the service role may know ---------------------------------------------------------------------------------------------------

// RunErased reports whether the run is a tombstone: the guard the memory write asks before every attempt (the run ended, then its
// conversation was deleted; the write must not recreate what the CMI is told to redact).
func (s *Store) RunErased(ctx context.Context, tenant, runID string) (bool, error) {
	var erased bool
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_tombstones WHERE id = $1)`, runID).Scan(&erased)
	})
	return erased, err
}

// threadGone refuses a create, replay or resume that names the id of a deleted conversation. Its owner is told GONE (410: the id is burnt for
// ever); anybody else is told what they would be told about a live thread of someone else (foreign: FORBIDDEN for a run, CONFLICT for a
// thread), so that the answer does not say that it was deleted.
func threadGone(ctx context.Context, tx pgx.Tx, threadID, owner, foreign string) error {
	if threadID == "" {
		return nil
	}
	var gone, mine bool
	if err := tx.QueryRow(ctx, `SELECT count(*) > 0, coalesce(bool_or(owner = $2), false) FROM thread_tombstones WHERE id = $1`, threadID, owner).Scan(&gone, &mine); err != nil {
		return err
	}
	switch {
	case !gone:
		return nil
	case mine:
		return fail("GONE", "the conversation was deleted; its id cannot be used again")
	case foreign == "CONFLICT":
		return fail("CONFLICT", "thread %s exists", threadID)
	}
	return fail("FORBIDDEN", "thread belongs to another user")
}

// RunTombstone tells a stream that asks for a run it cannot see why: GONE when the run is a tombstone the caller deleted themselves (the
// owner is kept only for a deletion), NOT_FOUND otherwise (not there, not theirs, or erased with the subject).
func (s *Store) RunTombstone(ctx context.Context, tenant, owner, runID string) error {
	var gone bool
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_tombstones WHERE id = $1 AND ($2 = '' OR owner = $2))`, runID, owner).Scan(&gone)
	})
	if err != nil {
		return err
	}
	if gone {
		return fail("GONE", "the conversation was deleted")
	}
	return fail("NOT_FOUND", "run not found")
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// verifyNeedles are what the verification looks for: the subject, the subject as the JSON text of a row spells it (quotes and backslashes
// escaped), and the ids of the runs and threads the erasure tombstoned.
func verifyNeedles(subject string, ids []string) []string {
	out := []string{subject}
	if b, err := json.Marshal(subject); err == nil {
		if esc := string(b[1 : len(b)-1]); esc != subject {
			out = append(out, esc)
		}
	}
	return append(out, ids...)
}
