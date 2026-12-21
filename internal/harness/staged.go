package harness

// D268-D286: files are delivered in two stages. A staging tool of the delivery service keeps the file and says what is in it (stagedDelivery); the HOST
// checks every segment of that text against the release's patterns and redactions, and only then calls the service's commit tool with the write ticket,
// or its discard tool. The write ticket goes to the commit tool and nowhere else. The model reads only what the HOST writes: a fixed text per reason, never a
// word of the file and never the stage number. The design is docs/adr/delivered-files-design-v2.md (section 2).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
	"idp-host/internal/agui"

	"idp-host/internal/guard"
	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
)

// Delivery is the delivery service of a gateway (D268), as the operator configured it.
type Delivery struct {
	Stage   []string
	Commit  string
	Discard string
}

const (
	formatDeliveryCommit  = "idp-delivery-commit"
	formatDeliveryDiscard = "idp-delivery-discard"
	segmentBoundary       = "\x1e" // U+001E: between segments of the full form, which are never joined
	fullMax               = 4 << 20
	defaultCheckBudget    = 60 * time.Second
	maxChecksAtOnce       = 2
)

var (
	hex32RE  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex64RE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	detailRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// mediaTypes are the types that are delivered, by extension (design 0.5). The media type a service reports must be the extension's.
var mediaTypes = map[string]string{
	".pdf": "application/pdf", ".md": "text/markdown", ".txt": "text/plain", ".csv": "text/csv", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

var verdicts = map[string]bool{"ok": true, "active_content": true, "unreadable": true, "encrypted": true, "not_allowed": true, "too_large": true, "check_timeout": true, "check_oom": true, "check_failed": true}

// parseStaged reads a stagedDelivery strictly: no unknown field, nothing after the object, every field the shape the contract gives it. wantName is the
// final name the HOST passed.
func parseStaged(raw json.RawMessage, wantName string) (*run.StagedDelivery, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var sd run.StagedDelivery
	if err := dec.Decode(&sd); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the stagedDelivery")
	}
	if !verdicts[sd.Verdict] {
		return nil, errors.New("unknown verdict")
	}
	if sd.Detail != "" && !detailRE.MatchString(sd.Detail) {
		return nil, errors.New("a detail that is not a word of the closed list")
	}
	if sd.Verdict != "ok" {
		// a refused file: the service dropped it (its stage, if it says one, is of no use), and it has no text; a stage or a hash that is there is what it is
		if sd.Forms != nil || sd.Stage != "" && !hex32RE.MatchString(sd.Stage) || sd.SHA256 != "" && !hex64RE.MatchString(sd.SHA256) {
			return nil, errors.New("a refusal that is not shaped as one")
		}
		return &sd, nil
	}
	ext := strings.ToLower(extOf(wantName))
	image := ext == ".png" || ext == ".jpg" || ext == ".jpeg"
	switch {
	case !hex32RE.MatchString(sd.Stage), !hex64RE.MatchString(sd.SHA256), sd.Size < 0:
		return nil, errors.New("a stage, a hash or a size that is not")
	case sd.Name != wantName:
		return nil, errors.New("another name than the one passed")
	case mediaTypes[ext] == "" || mediaTypeOf(sd.MediaType) != mediaTypes[ext]:
		return nil, errors.New("a media type that is not the extension's")
	case sd.Checked != "text" && sd.Checked != "partial" && sd.Checked != "image":
		return nil, errors.New("checked is not text, partial or image")
	case (sd.Checked == "image") != image:
		return nil, errors.New("checked is image for an image and only for an image") // design v2, appendix 8
	case sd.Checked == "image" && sd.Forms != nil:
		return nil, errors.New("forms of an image")
	case sd.Checked != "image" && (sd.Forms == nil || sd.Forms.Full == nil):
		return nil, errors.New("no full form")
	case sd.Forms != nil && len(*sd.Forms.Full) > fullMax:
		return nil, errors.New("a full form over 4 MiB")
	}
	return &sd, nil
}

func extOf(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i:]
	}
	return ""
}

func mediaTypeOf(s string) string {
	t, _, _ := strings.Cut(s, ";")
	return strings.ToLower(strings.TrimSpace(t))
}

// fileRefusalTexts are what the model reads when a file is not delivered: fixed words, by reason. Nothing of the file, its name or the service's own text is
// in them (design 2.4 item 9).
var fileRefusalTexts = map[string]string{
	"active_content":      "the file was not delivered: it holds something that runs or connects outside when it is opened (a macro, an external link, a field, a script, an embedded object); make the file without it",
	"unreadable":          "the file was not delivered: its structure is not accepted (if it is a PDF, save a clean copy with pypdf and export that one)",
	"encrypted":           "the file was not delivered: it is encrypted; export it without a password",
	"not_allowed":         "the file was not delivered: only pdf, docx, xlsx, pptx, md, txt, csv, png and jpg files are delivered",
	"too_large":           "the file was not delivered: it is too large, or has too much text to check; split it into several smaller files",
	"check_oom":           "the file was not delivered: it is too complex to check; split it into several smaller files",
	"check_timeout":       "the file could not be checked in time; make it smaller or simpler, and try again",
	"check_failed":        "the file could not be checked now; try again later",
	"member_text_blocked": refusalMemberText,
	"stage_gone":          "the delivery timed out before it was finished; export the file again",
	"busy":                "the delivery service is busy with this file; try again later",
	"capacity":            "the delivery service is busy; try again later",
	"rate_limited":        "too many files were exported in a minute; try again in a minute",
	"stage_malformed":     "the delivery service gave an answer that cannot be accepted; the file was not delivered",
	"stage_mismatch":      "an internal error: the file was not delivered",
	"no_delivery":         "the file could not be handed over: this request cannot deliver files",
	"commit_refused":      "the delivery service is not available now; no file can be delivered in this run",
	"commit_failed":       "the file could not be delivered",
	"delivery_unknown":    "it is not known whether the file was delivered; do not export it again, and tell the member",
}

// fileRefusalText is the text for a reason; one that is not in the table reads as the generic failure.
func fileRefusalText(reason string) string {
	if t, ok := fileRefusalTexts[reason]; ok {
		return t
	}
	return fileRefusalTexts["commit_failed"]
}

// transientFileReasons are the failures that are not the file's: the delivery is not done, and can be tried again. They are not counted as handled.
var transientFileReasons = map[string]bool{"check_timeout": true, "check_failed": true, "stage_gone": true, "busy": true, "capacity": true, "rate_limited": true}

// fileSignal is how the loop guard and the salvage read a reason from the tool message: a transient one is "transient:<reason>", every other one is
// "host:file_refused:<reason>", which is also what says the path is handled (design 2.4 items 10 and 13).
func fileSignal(reason string) string {
	if transientFileReasons[reason] {
		return "transient:" + reason
	}
	return fileRefusedPrefix + reason
}

const fileRefusedPrefix = "host:file_refused:"

// fileHandled reports whether a tool message's signal says that the file of the call was dealt with: refused for what it is, or never to be asked for again.
func fileHandled(signal string) bool { return strings.HasPrefix(signal, fileRefusedPrefix) }

// checkSegments checks the full form of a staged file segment by segment, the segments between U+001E boundaries, never joined: every segment against the
// blocked patterns (as written, without the characters that are not shown, in NFKC) and against the redactions, a redaction that finds anything being a
// refusal and nothing being rewritten. It returns "" when the file passes and the reason when it does not.
func checkSegments(o *guard.Output, full string) string {
	r, _ := checkSegmentsCtx(context.Background(), o, full)
	return r
}

// runCheck is how a file is checked; a test puts a slower or a blocked one in its place.
var runCheck = checkSegmentsCtx

// checkCostLimit bounds the work of checking a file: bytes of text times the patterns (and the three redactions) times the forms of the text that differ
// (as written, without the characters that are not shown, in NFKC). Measured: the worst this lets through takes about ten seconds on the development machine
// and about seventeen on a GitHub runner; TestTheWorstCaseThatTheBoundAllowsStaysWithinHalfTheBudget asserts that it stays within half of defaultCheckBudget; a file over it is refused as too large with "split it" (design v2, appendix 6).
const checkCostLimit = 400_000_000

const redactionCostUnits = 3 // the three redactions count as three patterns

// checkCostOver estimates the work of checking a text, and says whether it is over the bound.
func checkCostOver(o *guard.Output, full string) (bool, int64) {
	forms := int64(1)
	stripped := guard.StripInvisible(full)
	if stripped != full {
		forms++
	}
	if !norm.NFKC.IsNormalString(stripped) {
		forms++
	}
	cost := int64(len(full)) * int64(o.PatternCount()+redactionCostUnits) * forms
	return cost > checkCostLimit, cost
}

// boundedCheck checks the text in a goroutine of its own, within the budget: the caller is answered when the budget ends, whether the check has or not, and
// the place the check holds is given back only when the goroutine really ends (design v2, appendix 6): a check that does not end holds its place, and cannot
// be piled up on.
func (t *turn) boundedCheck(ctx context.Context, full string) (string, error) {
	bctx, cancel := context.WithTimeout(ctx, t.h.checkBudget())
	defer cancel()
	release, err := t.h.acquireCheck(bctx)
	if err != nil {
		return "", err
	}
	type result struct {
		reason string
		err    error
	}
	done := make(chan result, 1)
	check, output := runCheck, t.output // (read here, not in the goroutine, which may outlive the call)
	go func() {
		defer release()
		r, e := check(bctx, output, full)
		done <- result{r, e}
	}()
	select {
	case r := <-done:
		return r.reason, r.err
	case <-bctx.Done():
		select {
		case r := <-done:
			return r.reason, r.err
		default:
			return "", bctx.Err()
		}
	}
}

func checkSegmentsCtx(ctx context.Context, o *guard.Output, full string) (string, error) {
	for _, seg := range strings.Split(full, segmentBoundary) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if seg == "" {
			continue
		}
		if o.Check(seg) != "" {
			return "member_text_blocked", nil
		}
		if o.FileRedactHits(guard.StripInvisible(seg)) > 0 { // the precise rules of a file: a refused file costs more than a masked message (D279)
			return "member_text_blocked", nil
		}
	}
	return "", nil
}

// acquireCheck takes one of the places for checking a file; a process checks two at a time (design 2.4 item 7). The wait ends with the context.
func (h *Harness) acquireCheck(ctx context.Context) (func(), error) {
	h.checkOnce.Do(func() { h.checkSem = make(chan struct{}, maxChecksAtOnce) })
	select {
	case h.checkSem <- struct{}{}:
		return func() { <-h.checkSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *Harness) checkBudget() time.Duration {
	if h.CheckBudget > 0 {
		return h.CheckBudget
	}
	return defaultCheckBudget
}

// deliveryMetrics is implemented by a Metrics that counts the events of file delivery (D268): tool_dropped (a delivering tool that was not offered: it is not a
// staging tool of a ready delivery service), mismatch (a commit that is not the stage), withheld (a file not delivered, by reason).
type deliveryMetrics interface {
	DeliveryEvent(kind, detail string)
}

// warnDropped says once per process, per gateway and tool, that a delivering tool is not offered: the operator's to fix, and a line for every turn would flood.
func (h *Harness) warnDropped(gw *Gateway, tool string) {
	if _, seen := h.dropWarned.LoadOrStore(gw.Name+"\x00"+tool, true); seen {
		return
	}
	h.Log.Warn("a delivering tool is not offered: it is not a staging tool of a delivery service that is ready in this tool list", "gateway", gw.Name, "tool", tool, "deliveries", len(gw.Deliveries))
}

func (t *turn) deliveryEvent(kind, detail string) {
	if m, ok := t.h.Metrics.(deliveryMetrics); ok {
		m.DeliveryEvent(kind, detail)
	}
}

// ---- what the gateway lists

// schemaProps reads the properties of a tool's input schema with their formats.
func schemaProps(schema json.RawMessage) (props map[string]string, closed bool, ok bool) {
	var s struct {
		Properties map[string]struct {
			Format string `json:"format"`
		} `json:"properties"`
		AdditionalProperties *bool `json:"additionalProperties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return nil, false, false
	}
	props = map[string]string{}
	for k, v := range s.Properties {
		props[k] = v.Format
	}
	return props, s.AdditionalProperties == nil || !*s.AdditionalProperties, true
}

// validCommitSchema: a commit tool takes {stage, sha256, name, target} and nothing else; stage is marked idp-delivery-commit and target idp-delivery.
func validCommitSchema(schema json.RawMessage) bool {
	props, _, ok := schemaProps(schema)
	if !ok || len(props) != 4 || props["stage"] != formatDeliveryCommit || props["target"] != fileDelivery {
		return false
	}
	_, a := props["sha256"]
	_, b := props["name"]
	return a && b && !openToMore(schema)
}

// validDiscardSchema: a discard tool takes {stage} and nothing else, marked idp-delivery-discard.
func validDiscardSchema(schema json.RawMessage) bool {
	props, _, ok := schemaProps(schema)
	return ok && len(props) == 1 && props["stage"] == formatDeliveryDiscard && !openToMore(schema)
}

// openToMore says whether a schema allows properties it does not list (additionalProperties: true).
func openToMore(schema json.RawMessage) bool {
	var s struct {
		AdditionalProperties json.RawMessage `json:"additionalProperties"`
	}
	_ = json.Unmarshal(schema, &s)
	return strings.TrimSpace(string(s.AdditionalProperties)) == "true"
}

// isDeliveryServiceTool reports whether the schema belongs to a commit or a discard tool, whatever the operator configured: such a tool is never offered to a
// model (design 2.3 item 3).
func isDeliveryServiceTool(schema json.RawMessage) bool {
	var v any
	if json.Unmarshal(schema, &v) != nil {
		s := string(schema) // a schema that cannot be read is not trusted to say it is not one: the words decide
		return strings.Contains(s, formatDeliveryCommit) || strings.Contains(s, formatDeliveryDiscard)
	}
	return hasServiceFormat(v)
}

// hasServiceFormat looks for the formats as a value of "format", at any depth and under any keyword ($defs, anyOf, items, properties ...): the schema is
// decoded, so a word in a description or a default is not a format.
func hasServiceFormat(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if f, ok := x["format"].(string); ok && (f == formatDeliveryCommit || f == formatDeliveryDiscard) {
			return true
		}
		for _, e := range x {
			if hasServiceFormat(e) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if hasServiceFormat(e) {
				return true
			}
		}
	}
	return false
}

// planDeliveries reads the gateway's delivery services against what tools/list gave this turn: which staging tools may be offered (the service has a
// commit tool and a discard tool of the right shape in this very list), and which tools are the service's own and never offered.
func (t *turn) planDeliveries(gw *Gateway, tools []mcpclient.Tool) {
	t.stageSvc = map[string]*Delivery{}
	t.serviceOnly = map[string]bool{}
	t.heldBack = map[string]bool{}
	byName := map[string]mcpclient.Tool{}
	for _, tool := range tools {
		byName[tool.Name] = tool
		if isDeliveryServiceTool(tool.InputSchema) {
			t.serviceOnly[tool.Name] = true
		}
	}
	for i := range gw.Deliveries {
		svc := &gw.Deliveries[i]
		t.serviceOnly[svc.Commit], t.serviceOnly[svc.Discard] = true, true
		c, d := byName[svc.Commit], byName[svc.Discard]
		ready := c.Name != "" && d.Name != "" && validCommitSchema(c.InputSchema) && validDiscardSchema(d.InputSchema)
		for _, stage := range svc.Stage {
			if ready {
				t.stageSvc[stage] = svc
			} else {
				t.h.Log.Warn("a staging tool is not offered: its delivery service has no commit and discard tool of the right shape in this list", "tool", stage, "commit", svc.Commit, "discard", svc.Discard)
			}
		}
	}
}

// ---- the flow

// serviceCall calls a tool of the delivery service in the run's name: with the run's credential, renewed once when the gateway refuses it.
func (t *turn) serviceCall(ctx context.Context, name string, args json.RawMessage) (*mcpclient.CallResult, error) {
	bearer, err := t.gatewayBearer()
	if err != nil {
		return nil, err
	}
	call := func(b string) (*mcpclient.CallResult, error) {
		cctx, cancel := context.WithTimeout(ctx, t.h.ToolTimeout)
		defer cancel()
		return t.gateway.Client.CallTool(cctx, t.gateway.Endpoint, b, name, args)
	}
	res, err := call(bearer)
	if mcpclient.Unauthorized(err) {
		if bearer, err = t.refusedBearer(bearer); err != nil {
			return nil, err
		}
		if res, err = call(bearer); mcpclient.Unauthorized(err) {
			return nil, refusedCredential()
		}
	}
	return res, err
}

// discard drops a stage the HOST refused or whose check was cut short; what comes of it does not matter (the service drops it at its TTL anyway). It must work
// when the run's context is already cancelled (the deadline, a cancel), so it takes the credential the turn already has, without the lock that waits on the run.
func (t *turn) discard(svc *Delivery, stage string) {
	if !hex32RE.MatchString(stage) {
		return
	}
	bearer := t.gateway.StaticBearer
	if bearer == "" {
		if t.credMu.lock(context.Background()) == nil {
			if t.cred != nil && (t.cred.ExpiresAt.IsZero() || t.h.Now().Before(t.cred.ExpiresAt)) {
				bearer = t.cred.AccessToken
			}
			t.credMu.unlock()
		}
	}
	if bearer == "" {
		b, err := t.gatewayBearer()
		if err != nil {
			return
		}
		bearer = b
	}
	args, _ := json.Marshal(map[string]string{"stage": stage})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.callCtx), 10*time.Second)
	defer cancel()
	_, _ = t.gateway.Client.CallTool(ctx, t.gateway.Endpoint, bearer, svc.Discard, args)
}

// withheld is the outcome of a call whose file was not delivered, for a reason of the table.
func (t *turn) withheld(tc run.ToolCall, reason string) callOutcome {
	t.deliveryEvent("withheld", reason)
	t.stageWithheld = true
	return callOutcome{state: run.CallFailed, errText: fileRefusalText(reason), signal: fileSignal(reason),
		extra: []agui.Event{agui.Custom(agui.CustomFileWithheld, map[string]any{"toolCallId": tc.ID, "reason": reason})}}
}

// stageOutcome is what the two stages make of a call of a staging tool whose result is res: the check, then the commit or the discard. handled is false for
// a result the delivery code does not deal with (a tool that reported an error and said nothing of a stage), which is then dealt with as any failed call.
func (t *turn) stageOutcome(ctx context.Context, tc run.ToolCall, svc *Delivery, args json.RawMessage, res *mcpclient.CallResult, started time.Time) (o callOutcome, handled bool) {
	if len(res.Staged) == 0 {
		if res.IsError {
			return callOutcome{}, false
		}
		return t.withheld(tc, "stage_malformed"), true
	}
	want := ""
	if nm, ok := t.nameMarks[tc.Tool]; ok {
		var a map[string]json.RawMessage
		if json.Unmarshal(args, &a) == nil {
			_ = json.Unmarshal(a[nm.prop], &want)
		}
	}
	sd, err := parseStaged(res.Staged, want)
	if err != nil {
		var id struct {
			Stage string `json:"stage"`
		}
		_ = json.Unmarshal(res.Staged, &id)
		t.discard(svc, id.Stage)
		return t.withheld(tc, "stage_malformed"), true
	}
	if sd.Verdict != "ok" {
		return t.withheld(tc, sd.Verdict), true // the service dropped it already: nothing to discard
	}
	reason := ""
	if sd.Forms != nil {
		if over, _ := checkCostOver(t.output, *sd.Forms.Full); over {
			reason = "too_large" // refused before it is run: the work would be more than a check may take
		} else {
			var err error
			reason, err = t.boundedCheck(ctx, *sd.Forms.Full)
			if err != nil {
				if t.callCtx.Err() != nil {
					t.discard(svc, sd.Stage) // the run was cut short while the file was being checked: the stage is dropped at once
					return callOutcome{interrupted: true}, true
				}
				reason = "check_timeout"
			}
		}
	}
	if reason != "" {
		t.discard(svc, sd.Stage)
		return t.withheld(tc, reason), true
	}
	if err := t.loadTickets(); err != nil {
		return callOutcome{err: err}, true
	}
	if t.tickets == nil || t.tickets.Write == "" {
		t.discard(svc, sd.Stage)
		return t.withheld(tc, "no_delivery"), true
	}
	commit, _ := json.Marshal(map[string]string{"stage": sd.Stage, "sha256": sd.SHA256, "name": sd.Name, "target": t.tickets.Write})
	cres, err := t.serviceCall(context.WithoutCancel(ctx), svc.Commit, commit) // the file may be out when the run is cut short: the commit ends on its own timeout
	if err != nil {
		var failure *run.Failure
		switch {
		case errors.Is(err, errInterrupted):
			return callOutcome{interrupted: true}, true
		case errors.As(err, &failure):
			return callOutcome{failure: err}, true // the credential cannot be used: the run ends with it (D38)
		case strings.HasPrefix(signalForError(err, errors.Is(err, context.DeadlineExceeded)), "transient:"), t.callCtx.Err() != nil:
			return t.withheld(tc, "delivery_unknown"), true // the commit may have been done: it is not made again
		}
		t.h.Log.Warn("the gateway refused a commit", "run", t.claim.RunID, "tool", svc.Commit, "gateway", t.gateway.Name, "code", gatewayCode(err))
		t.withdrawService(svc) // the gateway refused it (no grant, a catalogue that moved): no more files this run
		return t.withheld(tc, "commit_refused"), true
	}
	if cres.IsError {
		code := errorCodeOf(cres)
		if code == "stage_mismatch" { // the service says the commit is not the stage: an alarm, on both sides
			t.h.Log.Error("a commit does not match its stage", "run", t.claim.RunID, "tool", svc.Commit, "code", code)
			t.deliveryEvent("mismatch", "")
		}
		if _, known := fileRefusalTexts[code]; !known || code == "member_text_blocked" {
			code = "commit_failed"
		}
		return t.withheld(tc, code), true
	}
	file := deliveredOf(cres)
	if file == nil || file.Ref == "" {
		return t.withheld(tc, "commit_failed"), true
	}
	if file.SHA256 != sd.SHA256 || file.Size != sd.Size || file.Name != sd.Name {
		// the file is out: what the event says is what the service says it delivered, and the difference is an alarm
		t.h.Log.Error("a delivered file is not the stage that was committed", "run", t.claim.RunID, "tool", tc.Tool)
		t.deliveryEvent("mismatch", "")
	}
	structured, _ := json.Marshal(map[string]any{"deliveredFile": file})
	ev := agui.Custom(agui.CustomFileDelivered, map[string]any{"toolCallId": tc.ID, "ref": file.Ref, "name": file.Name, "mediaType": file.MediaType, "size": file.Size, "sha256": file.SHA256, "checked": sd.Checked})
	text := fmt.Sprintf("delivered %s (%d bytes) to the member", file.Name, file.Size)
	return callOutcome{state: run.CallDone, result: text, ok: true, deliver: &ev,
		res: &mcpclient.CallResult{Content: []mcpclient.ContentBlock{{Type: "text", Text: text}}, StructuredContent: structured}}, true
}

// gatewayCode is the code a gateway gave for a refusal, to be logged: the JSON-RPC code and the HTTP status, never its words.
func gatewayCode(err error) string {
	var rpc *mcpclient.RPCError
	var he *mcpclient.HTTPError
	switch {
	case errors.As(err, &rpc):
		return fmt.Sprintf("rpc %d http %d", rpc.Code, rpc.HTTPStatus)
	case errors.As(err, &he):
		return fmt.Sprintf("http %d", he.Status)
	}
	return "error"
}

// withdrawService stops the turn from offering the staging tools of a service whose gateway refused the commit.
func (t *turn) withdrawService(svc *Delivery) {
	if t.lg == nil {
		return
	}
	for _, s := range svc.Stage {
		t.lg.withdrawn[s] = true
	}
}

type deliveredFile struct {
	Ref       string `json:"ref"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
}

func deliveredOf(res *mcpclient.CallResult) *deliveredFile {
	var s struct {
		File *deliveredFile `json:"deliveredFile"`
	}
	if json.Unmarshal(res.StructuredContent, &s) != nil {
		return nil
	}
	return s.File
}

func errorCodeOf(res *mcpclient.CallResult) string {
	var s struct {
		ErrorCode string `json:"errorCode"`
	}
	_ = json.Unmarshal(res.StructuredContent, &s)
	return strings.ToLower(strings.TrimSpace(s.ErrorCode))
}
