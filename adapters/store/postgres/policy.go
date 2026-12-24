package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/guard"
)

// Policy is a tenant's governance policy (ADR-0001 D15). Zero means unlimited.
type Policy struct {
	MaxConcurrentRuns int      `json:"maxConcurrentRuns"`
	TokensPerDay      int64    `json:"tokensPerDay"`
	MaxTokensPerRun   int64    `json:"maxTokensPerRun"`
	MaxTokensPerTree  int64    `json:"maxTokensPerTree"` // what a run and every sub-agent run below it may use together (D410)
	BlockedPatterns   []string `json:"blockedPatterns"`  // RE2 patterns no agent of the tenant may emit (D28)
	// ReasoningReplay "off" keeps the tenant's threads from giving a provider's reasoning back (D174): every thread has a gap, and a tool-using
	// request to a provider that thinks by default is made with thinking off. Empty is on, where the provider declares reasoningRoundTrip.
	ReasoningReplay string    `json:"reasoningReplay,omitempty"`
	UpdatedBy       string    `json:"updatedBy,omitempty"`
	UpdatedAt       time.Time `json:"updatedAt,omitzero"`
	Default         bool      `json:"default"` // true when the tenant has no stored policy
}

// DefaultPolicy applies to tenants without a stored policy.
var DefaultPolicy = Policy{MaxConcurrentRuns: 10, BlockedPatterns: []string{}, Default: true}

// Usage is a tenant's consumption over the rolling day plus what is in flight now.
type Usage struct {
	ActiveRuns     int   `json:"activeRuns"`
	RunsLast24h    int   `json:"runsLast24h"`
	TokensLast24h  int64 `json:"tokensLast24h"`
	TokensPerDay   int64 `json:"tokensPerDay"`
	MaxConcurrency int   `json:"maxConcurrentRuns"`
}

// Validate checks a policy.
func (p Policy) Validate() error {
	if p.MaxConcurrentRuns < 0 || p.MaxConcurrentRuns > 100000 || p.TokensPerDay < 0 || p.MaxTokensPerRun < 0 || p.MaxTokensPerTree < 0 {
		return fail("INVALID", "policy values must be >= 0 (0 = unlimited)")
	}
	if _, err := guard.CompilePatterns(p.BlockedPatterns); err != nil {
		return fail("INVALID", "blockedPatterns: %v", err)
	}
	if p.ReasoningReplay != "" && p.ReasoningReplay != "off" {
		return fail("INVALID", "reasoningReplay must be off or absent")
	}
	return nil
}

func policyOf(ctx context.Context, tx pgx.Tx, tenant string) (Policy, error) {
	var p Policy
	var by *string
	var patterns []byte
	err := tx.QueryRow(ctx, `SELECT max_concurrent_runs, tokens_per_day, max_tokens_per_run, max_tokens_per_tree, updated_by, updated_at, blocked_patterns, reasoning_replay FROM tenant_policies WHERE tenant_id = $1`, tenant).
		Scan(&p.MaxConcurrentRuns, &p.TokensPerDay, &p.MaxTokensPerRun, &p.MaxTokensPerTree, &by, &p.UpdatedAt, &patterns, &p.ReasoningReplay)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultPolicy, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(patterns, &p.BlockedPatterns); err != nil {
		return p, err
	}
	if p.BlockedPatterns == nil {
		p.BlockedPatterns = []string{}
	}
	if by != nil {
		p.UpdatedBy = *by
	}
	return p, nil
}

// GetPolicy returns the tenant's policy (the default when none is stored).
func (s *Store) GetPolicy(ctx context.Context, tenant string) (*Policy, error) {
	var p Policy
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		p, err = policyOf(ctx, tx, tenant)
		return err
	})
	return &p, err
}

// SetPolicy stores the tenant's policy.
func (s *Store) SetPolicy(ctx context.Context, tenant string, p Policy, by string) (*Policy, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	var out Policy
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		patterns, _ := json.Marshal(p.BlockedPatterns)
		if p.BlockedPatterns == nil {
			patterns = []byte(`[]`)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tenant_policies (tenant_id, max_concurrent_runs, tokens_per_day, max_tokens_per_run, updated_by, blocked_patterns, reasoning_replay, max_tokens_per_tree)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id) DO UPDATE SET max_concurrent_runs = EXCLUDED.max_concurrent_runs, tokens_per_day = EXCLUDED.tokens_per_day,
			  max_tokens_per_run = EXCLUDED.max_tokens_per_run, updated_by = EXCLUDED.updated_by, updated_at = now(), blocked_patterns = EXCLUDED.blocked_patterns, reasoning_replay = EXCLUDED.reasoning_replay,
			  max_tokens_per_tree = EXCLUDED.max_tokens_per_tree`,
			tenant, p.MaxConcurrentRuns, p.TokensPerDay, p.MaxTokensPerRun, by, patterns, p.ReasoningReplay, p.MaxTokensPerTree); err != nil {
			return err
		}
		if err := Audit(ctx, tx, tenant, by, "policy.set", "", p); err != nil {
			return err
		}
		var err error
		out, err = policyOf(ctx, tx, tenant)
		return err
	})
	return &out, err
}

// tokensLastDay is the tenant's token consumption in the rolling 24 hours.
func (s *Store) tokensLastDay(ctx context.Context, tx pgx.Tx) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, `SELECT coalesce(sum(prompt_tokens + completion_tokens), 0) FROM run_steps WHERE started_at >= $1`, s.now().Add(-24*time.Hour)).Scan(&n)
	return n, err
}

// activeRuns counts the active runs of the tenant and, of those, the owner's. A sub-agent run is its parent's owner's. The runs of an evaluation and every
// run under one are left out (D322): a run's purpose is not inherited, so each active run is followed to its root, over parents that may have ended, and
// the root says what it is for. UNION ALL: a UNION would make one row of two runs that look alike.
func activeRuns(ctx context.Context, tx pgx.Tx, tenant, owner string) (all, own int, err error) {
	err = tx.QueryRow(ctx, `WITH RECURSIVE up AS (
		SELECT owner, parent_run_id, purpose FROM runs WHERE tenant_id = $1 AND status IN `+activeStatuses+`
		UNION ALL
		SELECT up.owner, p.parent_run_id, p.purpose FROM up JOIN runs p ON p.tenant_id = $1 AND p.id = up.parent_run_id
	) SELECT count(*), count(*) FILTER (WHERE owner = $2) FROM up WHERE parent_run_id IS NULL AND coalesce(purpose, '') <> 'evaluation'`, tenant, owner).Scan(&all, &own)
	return all, own, err
}

// GetUsage reports the tenant's consumption against its policy.
func (s *Store) GetUsage(ctx context.Context, tenant string) (*Usage, error) {
	var u Usage
	err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		p, err := policyOf(ctx, tx, tenant)
		if err != nil {
			return err
		}
		u.TokensPerDay, u.MaxConcurrency = p.TokensPerDay, p.MaxConcurrentRuns
		if u.ActiveRuns, _, err = activeRuns(ctx, tx, tenant, ""); err != nil {
			return err
		}
		if u.TokensLast24h, err = s.tokensLastDay(ctx, tx); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE created_at >= $1`, s.now().Add(-24*time.Hour)).Scan(&u.RunsLast24h)
	})
	return &u, err
}
