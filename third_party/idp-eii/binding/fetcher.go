package binding

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
)

// Row is one object returned by a source: field name to a JSON value (string, bool, number, nested value).
type Row = map[string]any

// Fetcher gets the rows of a source. HOST implements it over MCP tool calls; it runs in trusted code, outside the
// model. params has been checked against the source's declaration (only declared names, right types, within range);
// the Fetcher must not take anything else from the graph or the model. A source of shape "object" returns exactly one
// row.
type Fetcher interface {
	Fetch(ctx context.Context, source string, params map[string]any) ([]Row, error)
}

// FetcherFunc makes a Fetcher of a function.
type FetcherFunc func(ctx context.Context, source string, params map[string]any) ([]Row, error)

func (f FetcherFunc) Fetch(ctx context.Context, source string, params map[string]any) ([]Row, error) {
	return f(ctx, source, params)
}

// Call is one recorded call of a MemoryFetcher.
type Call struct {
	Source string
	Params map[string]any
}

// MemoryFetcher is a fake in-memory Fetcher for tests (the contract tests of this repository and of HOST). It returns
// deep copies, so a test cannot see the Binder mutate its data and the Binder cannot alias it.
type MemoryFetcher struct {
	mu   sync.Mutex
	Data map[string][]Row // by source name
	Err  map[string]error // a source that fails
	// Respond, if set, decides the rows for a source and its params instead of Data
	Respond func(source string, params map[string]any) ([]Row, error)
	calls   []Call
}

// Calls returns the calls made so far, in order.
func (m *MemoryFetcher) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// Fetch implements Fetcher. An unknown source is an error, as a real tool call would be.
func (m *MemoryFetcher) Fetch(ctx context.Context, source string, params map[string]any) ([]Row, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.calls = append(m.calls, Call{source, clone(params).(map[string]any)})
	m.mu.Unlock()
	if err, ok := m.Err[source]; ok {
		return nil, err
	}
	if m.Respond != nil {
		rows, err := m.Respond(source, params)
		return cloneRows(rows), err
	}
	rows, ok := m.Data[source]
	if !ok {
		return nil, ErrNoSuchSource
	}
	return cloneRows(rows), nil
}

// ErrNoSuchSource is what a MemoryFetcher returns for a source it does not hold.
var ErrNoSuchSource = errNoSuchSource{}

type errNoSuchSource struct{}

func (errNoSuchSource) Error() string { return "memory fetcher: no such source" }

func cloneRows(rows []Row) []Row {
	if rows == nil {
		return nil
	}
	out := make([]Row, len(rows))
	for i, r := range rows {
		out[i], _ = clone(r).(map[string]any)
	}
	return out
}

// clone deep-copies a JSON-shaped value (maps, slices and scalars; other types are copied by value or through JSON).
func clone(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case map[string]any:
		if x == nil {
			return map[string]any(nil)
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = clone(e)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, e := range x {
			out[i], _ = clone(e).(map[string]any)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = clone(e)
		}
		return out
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return x
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return nil
		}
		var out any
		_ = json.Unmarshal(b, &out)
		return out
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
