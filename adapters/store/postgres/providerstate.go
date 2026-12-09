package postgres

// Provider state kept to be given back (ADR-0001 D174): the reasoning a provider returned for an assistant message, sealed per tenant, in a column
// of its own that only the run loader reads.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/credential"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// stateSealer seals provider state with a key derived for the tenant from the HOST's credential key; the tenant, thread and message are bound as
// additional data, so a sealed value cannot be moved to another message, thread or tenant.
type stateSealer struct{ box *credential.Box }

func newStateSealer(box *credential.Box) *stateSealer {
	if box == nil {
		return nil // without the key nothing is kept: the thread has a gap (the provider is asked with thinking off)
	}
	return &stateSealer{box: box}
}

func (s *stateSealer) tenantBox(tenant string) (*credential.Box, error) {
	return s.box.Derive("idp-host/provider-state/v1/" + tenant)
}

func stateAD(tenant, thread, message string) []byte {
	return []byte("idp-host/provider-state\x00" + tenant + "\x00" + thread + "\x00" + message)
}

type sealedState struct {
	Kind     string `json:"k"`
	Endpoint string `json:"e"`
	Model    string `json:"m"`
	Data     string `json:"d"`
}

func (s *stateSealer) seal(tenant, thread, message string, st *agui.ProviderState) ([]byte, error) {
	box, err := s.tenantBox(tenant)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(sealedState{Kind: st.Kind, Endpoint: st.Endpoint, Model: st.Model, Data: st.Data})
	if err != nil {
		return nil, err
	}
	return box.SealAD(plain, stateAD(tenant, thread, message))
}

// open returns nil for a value that does not open (another key, another row): it is a gap, never an error that stops a run.
func (s *stateSealer) open(tenant, thread, message string, blob []byte) *agui.ProviderState {
	box, err := s.tenantBox(tenant)
	if err != nil {
		return nil
	}
	plain, err := box.OpenAD(blob, stateAD(tenant, thread, message))
	if err != nil {
		return nil
	}
	var v sealedState
	if json.Unmarshal(plain, &v) != nil || v.Data == "" {
		return nil
	}
	return &agui.ProviderState{Kind: v.Kind, Endpoint: v.Endpoint, Model: v.Model, Data: v.Data}
}

// threadMessagesWithState is the run loader's read of the thread: the messages as threadMessages gives them, and on each assistant message the
// provider state that opens, with the bytes the thread holds in all. It is the only reader of the sealed column.
func (s *Store) threadMessagesWithState(ctx context.Context, tx pgx.Tx, tenant, threadID string) ([]agui.Message, int, error) {
	rows, err := tx.Query(ctx, `SELECT message, provider_state, state_bytes FROM thread_messages WHERE thread_id = $1 ORDER BY seq`, threadID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	sealer := newStateSealer(s.Box)
	out := []agui.Message{}
	total := 0
	for rows.Next() {
		var raw, blob []byte
		var size int
		if err := rows.Scan(&raw, &blob, &size); err != nil {
			return nil, 0, err
		}
		var m agui.Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, 0, err
		}
		total += size
		if len(blob) > 0 && sealer != nil && m.Role == agui.RoleAssistant {
			m.State = sealer.open(tenant, threadID, m.ID, blob)
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// ReasoningStored says whether provider state can be kept: sealing needs the credential key.
func (s *Store) ReasoningStored() bool { return s.Box != nil }

// NoteReasoningGap records that the thread was told once that its reasoning cannot be given back, and reports whether this call was the first. The flag
// and the event that tells it are one transaction (D192): neither without the other.
func (s *Store) NoteReasoningGap(ctx context.Context, c *run.Claim, ev agui.Event) (bool, error) {
	var first bool
	err := s.InTenant(ctx, c.TenantID, func(tx pgx.Tx) error {
		r, err := s.owned(ctx, tx, c)
		if err != nil {
			return err
		}
		var id string
		err = tx.QueryRow(ctx, `UPDATE threads SET reasoning_gap_noted = true WHERE id = $1 AND NOT reasoning_gap_noted RETURNING id`, r.ThreadID).Scan(&id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			first = false
			return nil
		case err != nil:
			return err
		}
		if err := appendEvents(ctx, tx, c.TenantID, c.RunID, []agui.Event{ev}); err != nil {
			return err
		}
		first = true
		return nil
	})
	return first, err
}

// PurgeResult is what a purge cleared: messages in all, and by the endpoint their state belonged to.
type PurgeResult struct {
	Messages   int64
	ByEndpoint map[string]int64
}

// PurgeProviderState is the operator's purge (idp-host purge-reasoning): it clears the sealed reasoning of one tenant, of one endpoint (model.NormalizeEndpoint
// reads the forms an operator has; one that is not recognised is refused), or of both, as the schema owner. At least one must be given. The rows and the
// messages stay; only the state goes, and the threads that held it have a gap from then on. Old versions of the rows in the table's pages, the WAL and the
// backups still hold the sealed values, and they open with the key derived from the credential key (D193).
func PurgeProviderState(ctx context.Context, ownerURL, tenant, endpoint string) (PurgeResult, error) {
	res := PurgeResult{ByEndpoint: map[string]int64{}}
	if tenant == "" && endpoint == "" {
		return res, errors.New("name a tenant, an endpoint, or both")
	}
	if endpoint != "" {
		var err error
		if endpoint, err = model.NormalizeEndpoint(endpoint); err != nil {
			return res, err
		}
	}
	pool, err := pgxpool.New(ctx, ownerURL)
	if err != nil {
		return res, err
	}
	defer pool.Close()
	var tenants []string
	if tenant != "" {
		tenants = []string{tenant}
	} else {
		rows, err := pool.Query(ctx, `SELECT id::text FROM tenants`)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return res, err
			}
			tenants = append(tenants, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
	}
	for _, id := range tenants {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, id); err != nil {
				return err
			}
			// (the tenant is named in the statement as well as bound: the owner of a test cluster may be a role that row security does not apply to)
			rows, err := tx.Query(ctx, `WITH old AS (SELECT tenant_id, thread_id, seq, state_endpoint FROM thread_messages WHERE tenant_id = $2 AND provider_state IS NOT NULL AND ($1 = '' OR state_endpoint = $1) FOR UPDATE),
				done AS (UPDATE thread_messages m SET provider_state = NULL, state_endpoint = NULL, state_bytes = 0 FROM old WHERE m.tenant_id = old.tenant_id AND m.thread_id = old.thread_id AND m.seq = old.seq RETURNING old.state_endpoint)
				SELECT coalesce(state_endpoint, ''), count(*) FROM done GROUP BY 1`, endpoint, id)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var ep string
				var n int64
				if err := rows.Scan(&ep, &n); err != nil {
					return err
				}
				res.ByEndpoint[ep] += n
				res.Messages += n
			}
			return rows.Err()
		})
		if err != nil {
			return res, fmt.Errorf("tenant %s: %w", id, err)
		}
	}
	return res, nil
}

// ReleasesFailing is the startup's look at the current release of every agent of every tenant: those that check refuses (D192: the configuration no longer
// lets them have their tools), as "tenant/agent vN: why". It reads as the service role, tenant by tenant.
func (s *Store) ReleasesFailing(ctx context.Context, check func(*agent.Document) error) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text FROM tenants ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	var tenants []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		tenants = append(tenants, id)
	}
	rows.Close()
	var out []string
	for _, tenant := range tenants {
		err := s.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT a.name, r.version, r.document FROM agents a JOIN agent_releases r ON r.id = a.current_release_id ORDER BY a.name`)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var name, doc string
				var version int
				if err := rows.Scan(&name, &version, &doc); err != nil {
					return err
				}
				var d agent.Document
				if json.Unmarshal([]byte(doc), &d) != nil {
					continue
				}
				if err := check(&d); err != nil {
					out = append(out, fmt.Sprintf("%s/%s v%d: %v", tenant, name, version, err))
				}
			}
			return rows.Err()
		})
		if err != nil {
			return out, err
		}
	}
	return out, nil
}
