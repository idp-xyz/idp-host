package postgres

// The refresh of a surface (ADR-0001 D313 onward): what it reads of the run, the claim of an attempt, and the one row it writes. Nothing here writes a
// run, a step, an event or a thread message, and no credential passes through.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
)

// SurfaceRefresh is the result of the last refresh of a surface that succeeded.
type SurfaceRefresh struct {
	Set         map[string]any // the member's values by data-model path; numbers as json.Number
	Snapshot    json.RawMessage
	Bound       json.RawMessage
	RefreshedAt time.Time
}

// SurfaceRun is a member's run with everything that decides whether its surface can be refreshed, read in one transaction.
type SurfaceRun struct {
	Run *run.Run
	// Release is the run's release: nil when it is not APPROVED, does not open today, or is not the one the run was made with.
	Release *agent.Document
	Current bool    // the release is still the agent's current one
	Graph   *string // the stored answer; nil when the thread has no surface message of the run
	Last    *SurfaceRefresh
}

// The outcomes of a claim or a write that are not failures of the database.
var (
	ErrSurfaceGone       = errors.New("the run of the surface is gone")
	ErrSurfaceBusy       = errors.New("too many refreshes of this member are in flight")
	ErrSurfaceSuperseded = errors.New("a newer refresh of the surface was started")
)

// SurfaceRun loads the run for its owner, who is named exactly: there is no "any owner" here (D315). A run that is not there, another member's or
// another tenant's is one and the same NOT_FOUND.
func (s *Store) SurfaceRun(ctx context.Context, tenant, owner, runID string) (*SurfaceRun, error) {
	var out SurfaceRun
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		if out.Run, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND owner = $2`, runID, owner)); err != nil {
			return err
		}
		var envelope *string
		err = tx.QueryRow(ctx, `SELECT r.envelope, coalesce(a.current_release_id = r.id, false) FROM agent_releases r JOIN agents a ON a.id = r.agent_id WHERE r.id = $1 AND r.status = 'APPROVED'`, out.Run.ReleaseID).Scan(&envelope, &out.Current)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var env agent.Envelope
		if envelope != nil && json.Unmarshal([]byte(*envelope), &env) == nil && env.Digest == out.Run.ReleaseDigest {
			if doc, err := agent.Open(&env); err == nil && doc.ReleaseID == out.Run.ReleaseID {
				out.Release = doc
			}
		}
		// the HOST's own message of this run: a message a caller supplied has no run_id
		var content string
		err = tx.QueryRow(ctx, `SELECT coalesce(message->>'content', '') FROM thread_messages WHERE thread_id = $1 AND run_id = $2 AND id = 'act_' || $2 AND message->>'kind' = $3 AND message->>'activityType' = $4`,
			out.Run.ThreadID, runID, agui.KindActivity, agent.ActivitySurface).Scan(&content)
		if err == nil {
			out.Graph = &content
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out.Last, err = lastRefresh(ctx, tx, runID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SurfaceRefreshed is the result of the last refresh, for the run's owner; NOT_FOUND also when the surface was never refreshed.
func (s *Store) SurfaceRefreshed(ctx context.Context, tenant, owner, runID string) (*SurfaceRefresh, error) {
	var out *SurfaceRefresh
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		if _, err = scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM runs WHERE id = $1 AND owner = $2`, runID, owner)); err != nil {
			return err
		}
		if out, err = lastRefresh(ctx, tx, runID); err == nil && out == nil {
			err = fail("NOT_FOUND", "run not found")
		}
		return err
	})
	return out, err
}

func lastRefresh(ctx context.Context, tx pgx.Tx, runID string) (*SurfaceRefresh, error) {
	var out SurfaceRefresh
	var set []byte
	err := tx.QueryRow(ctx, `SELECT member_set, snapshot, bound, refreshed_at FROM surface_refreshes WHERE run_id = $1 AND refreshed_at IS NOT NULL`, runID).Scan(&set, &out.Snapshot, &out.Bound, &out.RefreshedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(set))
	dec.UseNumber()
	return &out, dec.Decode(&out.Set)
}

// lockSurfaceRun holds the run against the barrier of a deletion or an erasure, which locks the same row before it marks it erased: whoever comes
// second sees what the first did. An erased run is not visible to this role.
func lockSurfaceRun(ctx context.Context, tx pgx.Tx, owner, runID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM runs WHERE id = $1 AND owner = $2 FOR SHARE`, runID, owner).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSurfaceGone
	}
	return err
}

// ClaimSurfaceRefresh starts an attempt on the surface of the run and returns its number. hold is the longest it can take: after it the attempt no
// longer counts as in flight. A member has at most limit other surfaces in flight; the claims of one member take turns, so that two at once cannot both
// be the last one allowed.
func (s *Store) ClaimSurfaceRefresh(ctx context.Context, tenant, owner, runID string, hold time.Duration, limit int) (int64, error) {
	var attempt int64
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := lockSurfaceRun(ctx, tx, owner, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('surface_refreshes/' || $1 || '/' || $2, 0))`, tenant, owner); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO surface_refreshes (tenant_id, run_id, owner, attempt, in_flight_until)
			SELECT $1, $2, $3, 1, now() + make_interval(secs => $4)
			WHERE (SELECT count(*) FROM surface_refreshes WHERE tenant_id = $1 AND owner = $3 AND run_id <> $2 AND in_flight_until > now()) < $5
			ON CONFLICT (tenant_id, run_id) DO UPDATE SET attempt = surface_refreshes.attempt + 1, in_flight_until = EXCLUDED.in_flight_until
			RETURNING attempt`, tenant, runID, owner, hold.Seconds(), limit).Scan(&attempt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSurfaceBusy
		}
		return err
	})
	return attempt, err
}

// EndSurfaceRefresh says that an attempt that failed is no longer in flight. The last result stays as it was.
func (s *Store) EndSurfaceRefresh(ctx context.Context, tenant, runID string, attempt int64) error {
	return s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE surface_refreshes SET in_flight_until = NULL WHERE run_id = $1 AND attempt = $2`, runID, attempt)
		return err
	})
}

// SaveSurfaceRefresh writes the result of an attempt and returns the time it is as of. It writes nothing when the run is gone (ErrSurfaceGone: the
// conversation was deleted or the subject erased since) or the attempt is not the newest (ErrSurfaceSuperseded). There is no audit record: those
// outlive an erasure (D107), and a member's refresh, like a member's run, is not an administrative act (D319).
func (s *Store) SaveSurfaceRefresh(ctx context.Context, tenant, owner, runID string, attempt int64, in SurfaceRefresh) (time.Time, error) {
	var at time.Time
	set, err := json.Marshal(in.Set)
	if err != nil {
		return at, err
	}
	err = s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := lockSurfaceRun(ctx, tx, owner, runID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `UPDATE surface_refreshes SET member_set = $3, snapshot = $4, bound = $5, refreshed_at = now(), in_flight_until = NULL
			WHERE run_id = $1 AND attempt = $2 RETURNING refreshed_at`, runID, attempt, set, []byte(in.Snapshot), []byte(in.Bound)).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSurfaceSuperseded
		}
		return err
	})
	return at, err
}
