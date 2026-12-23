package run

// D339, D340: the images of earlier runs of a conversation, shown to the model again. Nothing is kept for it beyond what every run keeps of itself:
// the descriptions of its files and which of them were images (Input.Attachments, Input.ImageRefs), the message they came with (Input.ImageMessage),
// and the events that say which ones a provider did not take.

import "slices"

// PastImage is an image of an earlier run that this run may show again: what that run recorded of the file, and the user message its pixels go back
// to. earlier:N is the N-th of Input.EarlierImages. It holds no ticket and no byte.
type PastImage struct {
	Attachment
	Message string `json:"message,omitempty"`
	// Refused: a provider refused a request that carried it, and it was about the images (agui.ImageRefusalCodes). It is not sent again.
	Refused bool `json:"refused,omitempty"`
}

// ImagePlace says which file each image of an earlier user message was, in the order of the message's own note (agui.HostMeta.Images, which has
// names and types only).
type ImagePlace struct {
	Message string   `json:"message"`
	Refs    []string `json:"refs"`
}

// ImageRun is what one run of a conversation says of images.
type ImageRun struct {
	ID      string
	Message string       // its user message ("" when the images had none)
	Images  []Attachment // the files it was given with a view ticket, in their order
	Refused []string     // the refs of the files a provider refused in it for what they are, its own and the earlier ones it showed again
}

// Past is what a new run takes from the earlier ones.
type Past struct {
	Images  []PastImage
	Places  []ImagePlace
	Ignored []string // the offered refs that no earlier run of the conversation had as an image
}

// ResolvePast takes from the history of a conversation (its runs that had images, newest first) the images that were offered: the newest run first
// and, within one, in the order of its message; a file that several messages had goes to the newest of them. attached are the files of the new run
// itself: they are not earlier ones, whatever was offered. A reference the conversation never had is ignored, and said.
func ResolvePast(history []ImageRun, offered, attached []string) Past {
	var out Past
	had := map[string]bool{}
	at := map[string]int{} // ref -> its place in out.Images
	refused := map[string]bool{}
	for _, r := range history {
		for _, ref := range r.Refused {
			refused[ref] = true
		}
		var refs []string
		concerned := false
		for _, a := range r.Images {
			had[a.Ref] = true
			refs = append(refs, a.Ref)
			offer, now := slices.Contains(offered, a.Ref), slices.Contains(attached, a.Ref)
			concerned = concerned || offer || now
			if !offer || now {
				continue
			}
			if i, ok := at[a.Ref]; !ok {
				at[a.Ref] = len(out.Images)
				out.Images = append(out.Images, PastImage{Attachment: a, Message: r.Message})
			} else if out.Images[i].Message == "" {
				out.Images[i].Message = r.Message
			}
		}
		if concerned && r.Message != "" {
			out.Places = append(out.Places, ImagePlace{Message: r.Message, Refs: refs})
		}
	}
	for i := range out.Images {
		out.Images[i].Refused = refused[out.Images[i].Ref]
	}
	for _, ref := range offered {
		if !had[ref] {
			out.Ignored = append(out.Ignored, ref)
		}
	}
	return out
}
