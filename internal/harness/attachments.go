package harness

// D226: the member's attachments are always told to the model, whether or not a tool can take them. A run whose agent has no tool that takes a file
// reference (a plain assistant, a web assistant) used to say nothing, and the member thought the file was ignored.

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
)

// maxOpeners bounds how many tool names a line of the note gives.
const maxOpeners = 5

// fileOpeners are the tools of this step that take a file reference (a property of format idp-attachment): offered to the model, not withdrawn,
// by the names the model reads, sorted. The names come from the gateway's catalogue; the HOST knows no more than that a tool takes a reference, so
// which type each takes is not said (the skills know).
func (t *turn) fileOpeners() []string {
	var out []string
	for _, tool := range t.tools {
		takes := false
		for _, f := range t.fileProps[tool.Name] {
			takes = takes || f == fileAttachment
		}
		if takes && (t.lg == nil || !t.lg.isWithdrawn(tool.Name)) {
			out = append(out, tool.Name)
		}
	}
	sort.Strings(out)
	return out
}

// shownEverywhere: the attachment is an image that every candidate of the run is given as an image (it was fetched and prepared, every candidate can
// see, and no candidate's window takes the images of the run in one piece). Only then may the files note say so: it is made once for the step and
// read by every candidate, and the note on the images (per candidate) says the rest.
func (t *turn) shownEverywhere(n int) bool {
	if !t.wantsImages() {
		return false
	}
	st := t.imgs()
	var item *imageItem
	for _, it := range st.items {
		if it.n == n {
			item = it
		}
	}
	if item == nil || item.img == nil {
		return false
	}
	for _, ref := range t.candidates() {
		if !t.canSee(ref) || st.off[candKey(ref)] {
			return false
		}
		if w := t.declaredWindow(ref); w > 0 && imageTokens(t.h.ModelImages[candKey(ref)], st.items) > w/4 {
			return false
		}
	}
	return true
}

// filesNote tells the model about the member's files and where its own files can go (D37, D226): names, types and sizes and, for each file, how it
// can be opened; never a ticket.
func (t *turn) filesNote() string {
	in := t.rc.Run.Input
	var delivers bool
	for _, props := range t.fileProps {
		for _, f := range props {
			delivers = delivers || f == fileDelivery
		}
	}
	if t.rc.Run.ParentRunID != "" {
		in.Attachments = nil // a sub-agent run has no file of the member's (D207): whatever its input says, it is told of none
	}
	if len(in.Attachments) == 0 && !(delivers && in.Delivery) {
		return ""
	}
	var b strings.Builder
	if len(in.Attachments) > 0 {
		openers := t.fileOpeners()
		if len(openers) > 0 {
			b.WriteString("The user attached these files to this request. A tool that takes a file accepts the reference on the left:\n")
		} else {
			b.WriteString("The user attached these files to this request:\n")
		}
		unopened := false
		list := openers
		if len(list) > maxOpeners {
			list = list[:maxOpeners]
		}
		for i, a := range in.Attachments {
			fmt.Fprintf(&b, "attachment:%d  %s  %s  %s", i+1, strconv.Quote(a.Name), a.MediaType, humanSize(a.Size))
			if len(openers) > 0 {
				b.WriteString(": open it with " + strings.Join(list, ", "))
			} else {
				b.WriteString(": no tool available to you can open it")
				if t.shownEverywhere(i + 1) {
					b.WriteString(" (shown to you as an image)")
				} else {
					unopened = true
				}
			}
			b.WriteString("\n")
		}
		if unopened {
			b.WriteString("Tell the user plainly which attachments you cannot open here, and do not guess or describe their contents.\n")
		}
	}
	if delivers && in.Delivery {
		b.WriteString("To give the user a file, deliver it with target output; they will see it on this request and can download it.\n")
	}
	return strings.TrimSpace(b.String())
}

// unopenableEvent is idp.host/attachments.unopenable (D226), when it is due: the run has attachments, no tool that takes a file reference is offered,
// the run's thread does not hold the mark of it yet, and some attachment is not shown as an image to the primary candidate. It names the references
// only.
func (t *turn) unopenableEvent() (agui.Event, bool) {
	in := t.rc.Run.Input
	if len(in.Attachments) == 0 || t.rc.Run.ParentRunID != "" || len(t.fileOpeners()) > 0 {
		return nil, false
	}
	for _, m := range t.messages {
		if m.Role == agui.RoleAssistant && m.Host != nil && m.Host.Unopenable && m.Host.Run == t.rc.Run.ID {
			return nil, false
		}
	}
	primary := t.candidates()[0]
	var refs []string
	for i := range in.Attachments {
		if t.shownTo(primary, i+1) {
			continue
		}
		refs = append(refs, "attachment:"+strconv.Itoa(i+1))
	}
	if len(refs) == 0 {
		return nil, false
	}
	return agui.Custom(agui.CustomAttachmentsUnopenable, map[string]any{"refs": refs, "count": len(refs)}), true
}

// shownTo: the candidate is given the attachment as an image.
func (t *turn) shownTo(ref agent.ModelRef, n int) bool {
	if !t.wantsImages() || !t.canSee(ref) || t.imgs().off[candKey(ref)] {
		return false
	}
	for _, it := range t.imgs().items {
		if it.n == n {
			return it.img != nil
		}
	}
	return false
}
