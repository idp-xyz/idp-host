package harness

// D226: the member's attachments are always told to the model, whether or not a tool can take them. A run whose agent has no tool that takes a file
// reference (a plain assistant, a web assistant) used to say nothing, and the member thought the file was ignored.

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"idp-host/internal/agui"
)

// maxOpeners bounds how many tool names a line of the note gives.
const maxOpeners = 5

// toolNameRE is the shape of a tool name the catalogue promises; a name of any other shape (a line break, a sentence) is not put in a note.
var toolNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// fileOpeners are the tools of this step that take a file reference (a property of format idp-attachment): offered to the model this step (while a
// run wraps up only the tools that deliver are, and none of them opens a file), not withdrawn, by the names the model reads, sorted. The names come
// from the gateway's catalogue and are checked for their shape. The HOST knows that a tool takes a reference and nothing about which type each takes:
// that is for the skills to say.
func (t *turn) fileOpeners() []string {
	var out []string
	wrap := t.wrappingUp()
	for _, tool := range t.tools {
		takes := false
		for _, f := range t.fileProps[tool.Name] {
			takes = takes || f == fileAttachment
		}
		if takes && !wrap && toolNameRE.MatchString(tool.Name) && (t.lg == nil || !t.lg.isWithdrawn(tool.Name)) {
			out = append(out, tool.Name)
		}
	}
	sort.Strings(out)
	return out
}

// imageSuffix ends the line of an attachment that is an image (D230). The files note does not judge whether the model sees it: the note on the
// images, made for each candidate, says that, and the two must not disagree. So the files note depends on the run's input and its tools only.
const imageSuffix = " (an image: the note on images says whether you can see it)"

// isImage: the attachment came with a view ticket, so the image pipeline takes it up (D202).
func (t *turn) isImage(ref string) bool {
	for _, r := range t.rc.Run.Input.ImageRefs {
		if r == ref {
			return true
		}
	}
	return false
}

// filesNote tells the model about the member's files and where its own files can go (D37, D226, D230): names, types and sizes and, for each file, how
// it can be opened; never a ticket.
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
		list := strings.Join(openers[:min(len(openers), maxOpeners)], ", ")
		if len(openers) > maxOpeners {
			list += fmt.Sprintf(", and %d more", len(openers)-maxOpeners)
		}
		unopened := false
		for i, a := range in.Attachments {
			fmt.Fprintf(&b, "attachment:%d  %s  %s  %s", i+1, strconv.Quote(a.Name), a.MediaType, humanSize(a.Size))
			image := t.isImage(a.Ref)
			if len(openers) > 0 {
				b.WriteString(": open it with " + list)
			} else {
				b.WriteString(": no tool available to you can open it")
				unopened = unopened || !image // (what the model sees of an image is the image note's to say)
			}
			if image {
				b.WriteString(imageSuffix)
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

// unopenableEvent is idp.host/attachments.unopenable (D226, D231), when it is due: the run has attachments, no tool that takes a file reference is
// offered, and the run's thread does not hold the mark of it yet. It lists the attachments that are not images (nothing opens them), and the images
// that the image pipeline did not show to the primary candidate, whatever the reason (refused, unavailable, dropped by its window, a primary that
// cannot see or has refused them). It names the references only.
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
	shown := map[int]bool{}
	if t.wantsImages() {
		for _, it := range t.imagePlan(t.candidates()[0]).active {
			if !it.earlier { // earlier:N is not attachment:N
				shown[it.n] = true
			}
		}
	}
	var refs []string
	for i, a := range in.Attachments {
		if t.isImage(a.Ref) && shown[i+1] {
			continue
		}
		refs = append(refs, "attachment:"+strconv.Itoa(i+1))
	}
	if len(refs) == 0 {
		return nil, false
	}
	return agui.Custom(agui.CustomAttachmentsUnopenable, map[string]any{"refs": refs, "count": len(refs)}), true
}
