// Package agui is the AG-UI carrier of an A2UI 1.0 surface (ADR-0001 D3): the encoding HOST sends to Workspace and
// the strict decoding of what comes back. It has no dependency on lab/.
//
// A surface travels as one ACTIVITY_SNAPSHOT event with activityType "a2ui-surface", replace true and
// content.a2ui_operations holding the A2UI messages. replace:true makes every snapshot the whole state of the
// surface (createSurface, updateDataModel, updateComponents), so only a whole valid tree is ever sent. A failure is
// a snapshot with a lone deleteSurface, which clears the surface; the run then ends with the host's own RUN_ERROR.
// A surface has one activity message: its messageId and its surfaceId are both "eii_<run id>". A user action comes
// back as forwardedProps.a2uiAction.userAction and starts a new run (DecodeUserAction); this package does not
// interpret it.
//
// Beside a2ui_operations, content of a surface whose money values are bare integers carries currency (the ISO 4217
// code) and minorDigits (the decimal digits of its minor unit, from catalog.MinorDigits), so that the reader never
// guesses them: both or neither, and no other key (ADR-0001 D30). Neither is there on a deleteSurface, on a catalog
// whose money values carry their own currency, or on an event made before the keys existed.
//
// The package carries a data model that the binder has already filled (package binding). It never fetches data.
package agui

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/idp-xyz/idp-eii/a2ui"
	"github.com/idp-xyz/idp-eii/catalog"
)

const (
	ActivityType   = "a2ui-surface"
	OperationsKey  = "a2ui_operations"
	ActionPropsKey = "a2uiAction"
	// CurrencyKey and MinorDigitsKey are the keys of content beside OperationsKey.
	CurrencyKey    = "currency"
	MinorDigitsKey = "minorDigits"
	// MaxSnapshotBytes is the most one snapshot event may carry (the lab stream's limit per event).
	MaxSnapshotBytes = 256 << 10
	maxActionBytes   = 2048
)

var (
	// ErrInvalid is returned for anything outside the profile, in either direction.
	ErrInvalid = errors.New("agui: invalid")
	// ErrTooLarge is a snapshot above MaxSnapshotBytes.
	ErrTooLarge = errors.New("agui: snapshot too large")
)

var (
	runIDPattern       = regexp.MustCompile(`^[a-f0-9]{32}$`)
	surfaceIDPattern   = regexp.MustCompile(`^eii_[a-f0-9]{32}$`)
	componentIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
)

// CatalogActions are the action names of the catalog (catalog.json): nothing else may come back from a client.
var CatalogActions = []string{"previewTarget", "previewReview"}

// ValidRunID reports whether s is a run id this package accepts: 32 lowercase hex digits.
func ValidRunID(s string) bool { return runIDPattern.MatchString(s) }

// ActivityID is the messageId of the one activity message of the run's surface.
func ActivityID(runID string) string { return "eii_" + runID }

// SurfaceID is the A2UI surfaceId of the run's surface (equal to ActivityID).
func SurfaceID(runID string) string { return "eii_" + runID }

// Snapshot wraps A2UI messages in an ACTIVITY_SNAPSHOT event. Every message's surfaceId must already be SurfaceID(runID).
// The operations are either one whole surface (createSurface, updateDataModel, updateComponents) or a lone deleteSurface.
// It does not modify ops. The event names no currency: a surface with bare-integer money is built by SurfaceSnapshot.
func Snapshot(runID string, ops []a2ui.Object) (a2ui.Object, error) {
	return snapshot(runID, ops, "")
}

// snapshot is Snapshot with the currency of the data model, "" for none.
func snapshot(runID string, ops []a2ui.Object, currency string) (a2ui.Object, error) {
	if !ValidRunID(runID) {
		return nil, ErrInvalid
	}
	if len(ops) == 1 {
		if _, err := checkOp(ops[0], "deleteSurface", runID); err != nil {
			return nil, err
		}
	} else {
		if len(ops) != 3 {
			return nil, ErrInvalid
		}
		for i, kind := range []string{"createSurface", "updateDataModel", "updateComponents"} {
			if _, err := checkOp(ops[i], kind, runID); err != nil {
				return nil, err
			}
		}
	}
	content := a2ui.Object{OperationsKey: append([]a2ui.Object(nil), ops...)}
	if currency != "" {
		digits, ok := catalog.MinorDigits(currency)
		if !ok {
			return nil, ErrInvalid
		}
		content[CurrencyKey], content[MinorDigitsKey] = currency, digits
	}
	ev := a2ui.Object{"type": "ACTIVITY_SNAPSHOT", "messageId": ActivityID(runID), "activityType": ActivityType, "content": content, "replace": true}
	if b, err := json.Marshal(ev); err != nil || len(b) > MaxSnapshotBytes {
		if err != nil {
			return nil, ErrInvalid
		}
		return nil, ErrTooLarge
	}
	return ev, nil
}

func checkOp(m a2ui.Object, kind, runID string) (a2ui.Object, error) {
	if len(m) != 2 || m["version"] != "1.0" {
		return nil, ErrInvalid
	}
	p, ok := m[kind].(a2ui.Object)
	if !ok || p["surfaceId"] != SurfaceID(runID) {
		return nil, ErrInvalid
	}
	return p, nil
}

// SurfaceSnapshot is the whole surface in one event: createSurface, updateDataModel at path "/" with the bound data
// model, updateComponents with the validated tree. currency is the ISO 4217 code of the data model's money values when
// they are bare integers in minor units (binding.Binder.SnapshotCurrency); content then carries it with its minor
// digits, and a code that catalog.MinorDigits does not know is ErrInvalid. It is "" for a catalog whose money values
// carry their own currency, and content then has neither key.
func SurfaceSnapshot(runID, catalogID, currency string, dataModel a2ui.Object, components []a2ui.Object) (a2ui.Object, error) {
	if catalogID == "" || dataModel == nil || len(components) == 0 || !ValidRunID(runID) {
		return nil, ErrInvalid
	}
	sid := SurfaceID(runID)
	msg := func(kind string, p a2ui.Object) a2ui.Object {
		p["surfaceId"] = sid
		return a2ui.Object{"version": "1.0", kind: p}
	}
	return snapshot(runID, []a2ui.Object{
		msg("createSurface", a2ui.Object{"catalogId": catalogID}),
		msg("updateDataModel", a2ui.Object{"path": "/", "value": dataModel}),
		msg("updateComponents", a2ui.Object{"components": components}),
	}, currency)
}

// DeleteSnapshot clears the surface; it is what a failed run sends after any snapshot has gone out.
func DeleteSnapshot(runID string) (a2ui.Object, error) {
	return Snapshot(runID, []a2ui.Object{{"version": "1.0", "deleteSurface": a2ui.Object{"surfaceId": SurfaceID(runID)}}})
}

// Decoded is a snapshot read back by Decode.
type Decoded struct {
	RunID     string
	Deleted   bool // a lone deleteSurface
	CatalogID string
	DataModel a2ui.Object
	// Components is the tree as the A2UI message carried it
	Components []a2ui.Object
	// Currency and MinorDigits are what content said about the data model's bare-integer money; Currency is "" (and
	// MinorDigits 0, which then means nothing) when it said nothing.
	Currency    string
	MinorDigits int
}

// Decode strictly reads an ACTIVITY_SNAPSHOT event: exactly the keys of the profile, the messageId rule, the three
// operations in order on one surface (or one deleteSurface), with or without currency and minorDigits (never on a
// deleteSurface), nothing else. It is for tests and for consumers that
// check what a host sent; Workspace has its own TypeScript adapter.
func Decode(raw []byte) (*Decoded, error) {
	if len(raw) > MaxSnapshotBytes {
		return nil, ErrTooLarge
	}
	var ev struct {
		Type         string          `json:"type"`
		MessageID    string          `json:"messageId"`
		ActivityType string          `json:"activityType"`
		Content      json.RawMessage `json:"content"`
		Replace      *bool           `json:"replace"`
	}
	if strictDecode(raw, &ev) != nil || ev.Type != "ACTIVITY_SNAPSHOT" || ev.ActivityType != ActivityType || ev.Replace == nil || !*ev.Replace {
		return nil, ErrInvalid
	}
	if len(ev.MessageID) != 36 || ev.MessageID[:4] != "eii_" || !ValidRunID(ev.MessageID[4:]) {
		return nil, ErrInvalid
	}
	runID := ev.MessageID[4:]
	// a map, not a struct: encoding/json would match a struct's keys in any case
	var keys map[string]json.RawMessage
	var content struct {
		Ops []map[string]json.RawMessage
	}
	if strictDecode(ev.Content, &keys) != nil || json.Unmarshal(keys[OperationsKey], &content.Ops) != nil {
		return nil, ErrInvalid
	}
	out := &Decoded{RunID: runID}
	rawCurrency, hasCurrency := keys[CurrencyKey]
	rawDigits, hasDigits := keys[MinorDigitsKey]
	switch {
	case len(keys) == 1:
	case len(keys) == 3 && hasCurrency && hasDigits:
		if json.Unmarshal(rawCurrency, &out.Currency) != nil {
			return nil, ErrInvalid
		}
		digits, ok := catalog.MinorDigits(out.Currency)
		// compared as written: null, "2" and 2.0 are not the number
		if !ok || string(rawDigits) != strconv.Itoa(digits) {
			return nil, ErrInvalid
		}
		out.MinorDigits = digits
	default:
		return nil, ErrInvalid
	}
	kinds := func(m map[string]json.RawMessage) (string, json.RawMessage, bool) {
		var v json.RawMessage
		var k string
		for key, val := range m {
			if key == "version" {
				if string(val) != `"1.0"` {
					return "", nil, false
				}
				continue
			}
			k, v = key, val
		}
		return k, v, len(m) == 2 && k != ""
	}
	sid := SurfaceID(runID)
	if len(content.Ops) == 1 {
		k, p, ok := kinds(content.Ops[0])
		var d struct {
			SurfaceID string `json:"surfaceId"`
		}
		if !ok || k != "deleteSurface" || strictDecode(p, &d) != nil || d.SurfaceID != sid || len(keys) != 1 {
			return nil, ErrInvalid
		}
		out.Deleted = true
		return out, nil
	}
	if len(content.Ops) != 3 {
		return nil, ErrInvalid
	}
	for i, want := range []string{"createSurface", "updateDataModel", "updateComponents"} {
		k, p, ok := kinds(content.Ops[i])
		if !ok || k != want {
			return nil, ErrInvalid
		}
		switch i {
		case 0:
			var c struct {
				SurfaceID string `json:"surfaceId"`
				CatalogID string `json:"catalogId"`
			}
			if strictDecode(p, &c) != nil || c.SurfaceID != sid || c.CatalogID == "" {
				return nil, ErrInvalid
			}
			out.CatalogID = c.CatalogID
		case 1:
			var d struct {
				SurfaceID string      `json:"surfaceId"`
				Path      string      `json:"path"`
				Value     a2ui.Object `json:"value"`
			}
			if strictDecode(p, &d) != nil || d.SurfaceID != sid || d.Path != "/" || d.Value == nil {
				return nil, ErrInvalid
			}
			out.DataModel = d.Value
		case 2:
			var c struct {
				SurfaceID  string        `json:"surfaceId"`
				Components []a2ui.Object `json:"components"`
			}
			if strictDecode(p, &c) != nil || c.SurfaceID != sid || len(c.Components) == 0 {
				return nil, ErrInvalid
			}
			out.Components = c.Components
		}
	}
	return out, nil
}

func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return ErrInvalid
	}
	return nil
}

// UserAction is the A2UI 1.0 client-to-server action, as carried in forwardedProps.a2uiAction.userAction.
type UserAction struct {
	Name              string         `json:"name"`
	SurfaceID         string         `json:"surfaceId"`
	SourceComponentID string         `json:"sourceComponentId"`
	Timestamp         string         `json:"timestamp"`
	Context           map[string]any `json:"context"`
}

// DecodeUserAction returns the validated action in forwardedProps, or nil when there is none. The envelope has the one
// key userAction; the action has exactly the A2UI fields, a catalog action name, a surfaceId of the eii_<run> form, a
// component id, an RFC 3339 timestamp and a context object, in at most 2048 bytes. The action is a request, not an
// authority: the host decides what it means and checks it against the user's session.
func DecodeUserAction(forwardedProps map[string]any) (*UserAction, error) {
	raw, ok := forwardedProps[ActionPropsKey]
	if !ok {
		return nil, nil
	}
	env, ok := raw.(map[string]any)
	if !ok || len(env) != 1 {
		return nil, ErrInvalid
	}
	b, err := json.Marshal(env["userAction"])
	if err != nil || len(b) > maxActionBytes {
		return nil, ErrInvalid
	}
	var a UserAction
	if strictDecode(b, &a) != nil || !catalogAction(a.Name) || !surfaceIDPattern.MatchString(a.SurfaceID) || !componentIDPattern.MatchString(a.SourceComponentID) || a.Context == nil {
		return nil, ErrInvalid
	}
	if _, err = time.Parse(time.RFC3339, a.Timestamp); err != nil {
		return nil, ErrInvalid
	}
	return &a, nil
}

func catalogAction(name string) bool {
	for _, n := range CatalogActions {
		if n == name {
			return true
		}
	}
	return false
}
