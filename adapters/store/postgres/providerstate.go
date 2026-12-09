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

	"idp-host/internal/agui"
	"idp-host/internal/credential"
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

// NoteReasoningGap records that the thread was told once that its reasoning cannot be given back, and reports whether this call was the first.
func (s *Store) NoteReasoningGap(ctx context.Context, c *run.Claim) (bool, error) {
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
		first = true
		return nil
	})
	return first, err
}

// PurgeProviderState is the operator's purge (idp-host purge-reasoning): it clears the sealed reasoning of one tenant, of one endpoint (provider
// kind and host, model.EndpointID), or of both, as the schema owner. At least one of them must be given. The rows and the messages stay; only the
// state goes, and the threads that held it have a gap from then on. It returns how many messages lost their state.
func PurgeProviderState(ctx context.Context, ownerURL, tenant, endpoint string) (int64, error) {
	if tenant == "" && endpoint == "" {
		return 0, errors.New("name a tenant, an endpoint, or both")
	}
	pool, err := pgxpool.New(ctx, ownerURL)
	if err != nil {
		return 0, err
	}
	defer pool.Close()
	var tenants []string
	if tenant != "" {
		tenants = []string{tenant}
	} else {
		rows, err := pool.Query(ctx, `SELECT id::text FROM tenants`)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return 0, err
			}
			tenants = append(tenants, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}
	var total int64
	for _, id := range tenants {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, id); err != nil {
				return err
			}
			// (the tenant is named in the statement as well as bound: the owner of a test cluster may be a role that row security does not apply to)
			tag, err := tx.Exec(ctx, `UPDATE thread_messages SET provider_state = NULL, state_endpoint = NULL, state_bytes = 0
				WHERE tenant_id = $2 AND provider_state IS NOT NULL AND ($1 = '' OR state_endpoint = $1)`, endpoint, id)
			if err != nil {
				return err
			}
			total += tag.RowsAffected()
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("tenant %s: %w", id, err)
		}
	}
	return total, nil
}
