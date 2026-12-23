package run

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Caller options are carried in AG-UI forwardedProps under the "idp.host/" prefix (ADR-0001 D19).
// Other keys are the caller's business and are kept untouched; an unknown "idp.host/" key is an
// error, so a caller never believes an option took effect when it did not.
const (
	OptExecutionRef    = "idp.host/executionRef"
	OptToolExecution   = "idp.host/toolExecution"
	OptReleaseDigest   = "idp.host/releaseDigest"
	OptMaxOutputTokens = "idp.host/maxOutputTokens"
	OptAttachments     = "idp.host/attachments"
	OptDelivery        = "idp.host/delivery"
	OptEarlierImages   = "idp.host/earlierImages"
)

// MaxAttachments bounds the files one run may be given.
const MaxAttachments = 10

// MaxEarlierImages bounds the images of earlier runs a caller may offer (contract 1.23.0, D339). The HOST shows fewer (harness.maxEarlierShown): the
// others stand in for the ones it cannot show.
const MaxEarlierImages = 4

// Attachment is a member's file the caller hands to a run (platform ADR-0002 F2, F3; D37): what the model is told about
// it, and the read ticket the HOST puts in place of attachment:N in a file-taking tool's arguments. The ticket is sealed
// apart from the run's input and never reaches the model, the event log or the gateway's records.
type Attachment struct {
	Ref       string `json:"ref"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	// Sensitivity is how the file's owner system classifies it (public, internal, confidential, restricted; absent =
	// internal). A file above the tenant's ceiling is not given to a run whose release may use an external model (D43).
	Sensitivity string `json:"sensitivity,omitempty"`
	Ticket      string `json:"ticket,omitempty"`
	// ViewTicket (contract 1.17.0, D202) lets the HOST fetch the image to show it to a model that can see. Only for image/png and
	// image/jpeg. Like Ticket it is sealed apart from the run's input and never stored with the description.
	ViewTicket string `json:"viewTicket,omitempty"`
}

// ViewableTypes are the media types a view ticket may be given for, and the only ones an image is shown for (D202).
var ViewableTypes = map[string]bool{"image/png": true, "image/jpeg": true}

// Viewable reports whether a file of this media type may be shown to a model as an image.
func Viewable(mediaType string) bool { return ViewableTypes[mediaType] }

// Sensitivity levels, lowest first (the CMI's, idp-cmi ADR-0001 D29).
var sensitivityRank = map[string]int{"public": 0, "internal": 1, "confidential": 2, "restricted": 3}

// SensitivityRank orders the levels; an absent level counts as internal. ok is false for anything else.
func SensitivityRank(level string) (rank int, ok bool) {
	if level == "" {
		level = "internal"
	}
	rank, ok = sensitivityRank[level]
	return rank, ok
}

// Delivery lets a run hand files to its owner: the write ticket the HOST puts in place of output.
type Delivery struct {
	Ticket string `json:"ticket"`
}

// Options are the parsed caller options. Their JSON form is the contract object RunOptions
// (idp.telos.host 1.2.0): the idp.host/ keys of forwardedProps.
type Options struct {
	ExecutionRef    string       `json:"idp.host/executionRef,omitempty"`    // reference to the caller's execution (EER), recorded on the run
	ToolExecution   string       `json:"idp.host/toolExecution,omitempty"`   // "" (server) or ToolExecutionCaller
	ReleaseDigest   string       `json:"idp.host/releaseDigest,omitempty"`   // run exactly this approved release of the agent
	MaxOutputTokens int          `json:"idp.host/maxOutputTokens,omitempty"` // caps the release's model output limit
	Attachments     []Attachment `json:"idp.host/attachments,omitempty"`     // the member's files for this run (D37)
	Delivery        *Delivery    `json:"idp.host/delivery,omitempty"`        // the run may deliver files to its owner (D37)
	// EarlierImages are images of earlier runs of the conversation that this run may be shown again (contract 1.23.0, D339)
	EarlierImages []EarlierImage `json:"idp.host/earlierImages,omitempty"`
}

// EarlierImage is an image of an earlier run of the conversation as the caller names it: the reference it had there, and a view ticket signed for
// this run. What the file was (its name, its type, its digest, its level) the HOST takes from the run that had it, never from the caller (D339).
type EarlierImage struct {
	Ref        string `json:"ref"`
	ViewTicket string `json:"viewTicket"`
}

var (
	refRE    = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	fileRef  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ticketRE = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
	mediaRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)
)

// validName: a file name the model may be told, one line of printable characters.
func validName(s string) bool {
	if s == "" || len(s) > 255 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}

func validTicket(s string) bool { return len(s) <= 8192 && ticketRE.MatchString(s) }

// strict decodes a JSON object into v, refusing unknown fields and trailing data.
func strict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing data")
	}
	return nil
}

// ParseOptions reads the idp.host/ options of forwardedProps (absent or null = no options).
func ParseOptions(raw json.RawMessage) (Options, error) {
	var o Options
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return o, nil
	}
	var props map[string]json.RawMessage
	if err := json.Unmarshal(raw, &props); err != nil {
		return o, fmt.Errorf("forwardedProps must be an object")
	}
	for key, value := range props {
		if !strings.HasPrefix(key, "idp.host/") {
			continue
		}
		switch key {
		case OptExecutionRef:
			if err := json.Unmarshal(value, &o.ExecutionRef); err != nil || !refRE.MatchString(o.ExecutionRef) {
				return o, fmt.Errorf("%s must be 1-256 visible ASCII characters", key)
			}
		case OptToolExecution:
			if err := json.Unmarshal(value, &o.ToolExecution); err != nil || (o.ToolExecution != "server" && o.ToolExecution != ToolExecutionCaller) {
				return o, fmt.Errorf("%s must be server or caller", key)
			}
			if o.ToolExecution == "server" {
				o.ToolExecution = ""
			}
		case OptReleaseDigest:
			if err := json.Unmarshal(value, &o.ReleaseDigest); err != nil || !digestRE.MatchString(o.ReleaseDigest) {
				return o, fmt.Errorf("%s must be sha256:<64 hex>", key)
			}
		case OptMaxOutputTokens:
			if err := json.Unmarshal(value, &o.MaxOutputTokens); err != nil || o.MaxOutputTokens < 1 || o.MaxOutputTokens > 1<<20 {
				return o, fmt.Errorf("%s must be an integer in [1, 1048576]", key)
			}
		case OptAttachments:
			var list []json.RawMessage
			if err := json.Unmarshal(value, &list); err != nil || len(list) == 0 || len(list) > MaxAttachments {
				return o, fmt.Errorf("%s must be an array of 1-%d files", key, MaxAttachments)
			}
			seen := map[string]bool{}
			for i, item := range list {
				var a Attachment
				if err := strict(item, &a); err != nil || !fileRef.MatchString(a.Ref) || !validName(a.Name) || !mediaRE.MatchString(a.MediaType) ||
					a.Size < 0 || a.Size > 1<<31 || !sha256RE.MatchString(a.SHA256) || !validTicket(a.Ticket) || seen[a.Ref] {
					return o, fmt.Errorf("%s[%d] must be {ref, name, mediaType, size, sha256, ticket[, sensitivity, viewTicket]} with a distinct ref, a one-line name and a signed ticket", key, i)
				}
				var rawItem map[string]json.RawMessage
				_ = json.Unmarshal(item, &rawItem)
				if _, present := rawItem["viewTicket"]; present && (!validTicket(a.ViewTicket) || !Viewable(a.MediaType)) { // present, and not a ticket (null and "" included), or not for an image
					return o, fmt.Errorf("%s[%d].viewTicket must be a signed ticket, and only for image/png or image/jpeg", key, i)
				}
				var given map[string]json.RawMessage
				_ = json.Unmarshal(item, &given)
				if _, ok := sensitivityRank[a.Sensitivity]; given["sensitivity"] != nil && !ok { // present, and not a level (null and "" included)
					return o, fmt.Errorf("%s[%d].sensitivity must be public, internal, confidential or restricted", key, i)
				}
				seen[a.Ref] = true
				o.Attachments = append(o.Attachments, a)
			}
		case OptDelivery:
			var d Delivery
			if err := strict(value, &d); err != nil || !validTicket(d.Ticket) {
				return o, fmt.Errorf("%s must be {ticket} with a signed ticket", key)
			}
			o.Delivery = &d
		case OptEarlierImages:
			var list []json.RawMessage
			if err := json.Unmarshal(value, &list); err != nil || len(list) == 0 || len(list) > MaxEarlierImages {
				return o, fmt.Errorf("%s must be an array of 1-%d images", key, MaxEarlierImages)
			}
			seen := map[string]bool{}
			for i, item := range list {
				var e EarlierImage
				if err := strict(item, &e); err != nil || !fileRef.MatchString(e.Ref) || !validTicket(e.ViewTicket) || seen[e.Ref] {
					return o, fmt.Errorf("%s[%d] must be {ref, viewTicket} with a distinct ref and a signed ticket", key, i)
				}
				seen[e.Ref] = true
				o.EarlierImages = append(o.EarlierImages, e)
			}
		default:
			return o, fmt.Errorf("unknown option %s", key)
		}
	}
	return o, nil
}

// WithoutFileOptions returns forwardedProps without the file options: their tickets are sealed apart from the run's
// input (D37), and the attachments' description is kept in Input.Attachments.
func WithoutFileOptions(raw json.RawMessage) json.RawMessage {
	var props map[string]json.RawMessage
	if json.Unmarshal(raw, &props) != nil {
		return raw
	}
	found := false
	for _, key := range []string{OptAttachments, OptDelivery, OptEarlierImages} {
		if _, ok := props[key]; ok {
			found = true
			delete(props, key)
		}
	}
	if !found {
		return raw
	}
	out, _ := json.Marshal(props)
	return out
}

// FileTickets are a run's sealed file tickets: Read[i] is the ticket of attachment:i+1, Write the delivery ticket.
type FileTickets struct {
	Read  []string `json:"read,omitempty"`
	Write string   `json:"write,omitempty"`
	// View[i] is the view ticket of attachment:i+1 ("" when it has none); absent when no attachment has one (D202). Only the HOST itself reads
	// it, to fetch an image: it is never put in a tool's arguments (fileArguments substitutes Read only).
	View []string `json:"view,omitempty"`
	// Earlier[i] is the view ticket of earlier:i+1, an image of an earlier run of the conversation ("" when it is not to be fetched); absent when the
	// run has none (D339). Like View it is only for the HOST's own fetch.
	Earlier []string `json:"earlier,omitempty"`
}

// EarlierTicket returns the view ticket of earlier:n (1-based), "" when there is none.
func (t *FileTickets) EarlierTicket(n int) string {
	if t == nil || n < 1 || n > len(t.Earlier) {
		return ""
	}
	return t.Earlier[n-1]
}

// ViewTicket returns the view ticket of attachment:n (1-based), "" when there is none.
func (t *FileTickets) ViewTicket(n int) string {
	if t == nil || n < 1 || n > len(t.View) {
		return ""
	}
	return t.View[n-1]
}

// Tickets returns the options' tickets (nil when there are none).
func (o Options) Tickets() *FileTickets {
	if len(o.Attachments) == 0 && o.Delivery == nil {
		return nil
	}
	t := &FileTickets{}
	viewed := false
	for _, a := range o.Attachments {
		t.Read = append(t.Read, a.Ticket)
		t.View = append(t.View, a.ViewTicket)
		viewed = viewed || a.ViewTicket != ""
	}
	if !viewed {
		t.View = nil
	}
	if o.Delivery != nil {
		t.Write = o.Delivery.Ticket
	}
	return t
}

// StoredAttachments is the description of the options' attachments as it is stored with the run and hashed for idempotency: without
// either ticket (D37, D202).
func (o Options) StoredAttachments() []Attachment {
	out := make([]Attachment, 0, len(o.Attachments))
	for _, a := range o.Attachments {
		a.Ticket, a.ViewTicket = "", ""
		out = append(out, a)
	}
	return out
}

// ViewClaims are what the HOST reads of a view ticket without verifying it (the Workspace verifies the signature, the audience and the
// expiry): whom it is for, which run and which file.
type ViewClaims struct {
	Tenant      string `json:"tenant_id"`
	Kind        string `json:"kind"`
	File        string `json:"file"`
	Run         string `json:"run"`
	Sensitivity string `json:"sensitivity"`
}

// peekView checks one view ticket without verifying it (D202): kind view, the caller's tenant, this run, this very file, and a sensitivity that is a
// level or absent. It returns the sensitivity the ticket claims, or why it is refused; neither ever contains the ticket.
func peekView(ticket, ref, tenant, runID string) (level, why string) {
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 || len(ticket) > 8192 {
		return "", "is not a ticket"
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "is not a ticket"
	}
	var c ViewClaims
	if json.Unmarshal(raw, &c) != nil {
		return "", "is not a ticket"
	}
	switch {
	case c.Kind != "view":
		return "", "is not a view ticket"
	case tenant == "" || c.Tenant != tenant:
		return "", "is not for this tenant"
	case runID == "" || c.Run != runID:
		return "", "is not for this run (the request needs the runId the ticket was signed for)"
	case c.File == "" || c.File != ref:
		return "", "is not for this file"
	}
	if c.Sensitivity != "" {
		if _, ok := sensitivityRank[c.Sensitivity]; !ok {
			return "", "claims a sensitivity that is not a level"
		}
	}
	return c.Sensitivity, ""
}

// PeekViewTickets checks the view tickets of the options without verifying them (D202). It returns the sensitivity each ticket claims ("" for an
// attachment without a view ticket, or a ticket that claims none). The error names the attachment and never contains the ticket.
func (o Options) PeekViewTickets(tenant, runID string) ([]string, error) {
	claimed := make([]string, len(o.Attachments))
	for i, a := range o.Attachments {
		if a.ViewTicket == "" {
			continue
		}
		level, why := peekView(a.ViewTicket, a.Ref, tenant, runID)
		if why != "" {
			return nil, fmt.Errorf("%s[%d].viewTicket %s", OptAttachments, i, why)
		}
		claimed[i] = level
	}
	return claimed, nil
}

// PeekEarlierImages does the same for the tickets of the earlier images (D339).
func (o Options) PeekEarlierImages(tenant, runID string) ([]string, error) {
	claimed := make([]string, len(o.EarlierImages))
	for i, e := range o.EarlierImages {
		level, why := peekView(e.ViewTicket, e.Ref, tenant, runID)
		if why != "" {
			return nil, fmt.Errorf("%s[%d].viewTicket %s", OptEarlierImages, i, why)
		}
		claimed[i] = level
	}
	return claimed, nil
}

// EarlierRefs are the references of the earlier images as the caller sent them: what of them is in the request's digest (their tickets are signed
// afresh for each request).
func (o Options) EarlierRefs() []string {
	var out []string
	for _, e := range o.EarlierImages {
		out = append(out, e.Ref)
	}
	return out
}

// RaiseSensitivity sets each attachment's sensitivity to the higher of its description's and the level its view ticket claims (D202): that is
// the level that is screened and stored. A claim that is not higher changes nothing.
func (o *Options) RaiseSensitivity(claimed []string) {
	for i := range o.Attachments {
		if i < len(claimed) {
			o.Attachments[i].Sensitivity = HigherSensitivity(o.Attachments[i].Sensitivity, claimed[i])
		}
	}
}

// HigherSensitivity is level, or claimed where that is a higher one (an absent level is internal, and an absent claim says nothing).
func HigherSensitivity(level, claimed string) string {
	if claimed == "" {
		return level
	}
	have, _ := SensitivityRank(level)
	if want, _ := SensitivityRank(claimed); want > have {
		return claimed
	}
	return level
}
