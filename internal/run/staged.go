package run

// StagedDelivery is what a staging tool of a delivery service says of the file it keeps (contract idp.telos.host 1.18.0, ADR-0001 D268): the producer is
// idp-sandbox, the consumer is the HOST. It is carried in the structuredContent of the staging call as "stagedDelivery", and the HOST's client takes it out
// as it decodes the result, so that nothing but the delivery code reads it.
//
// Full is UTF-8 text divided into segments by U+001E. A segment is never joined to the next: a consumer checks every segment on its own. A U+001E that the
// file itself had was made a space by the producer.
type StagedDelivery struct {
	Stage     string       `json:"stage,omitempty"`  // 32 hexadecimal digits: 128 random bits; only with an ok verdict
	SHA256    string       `json:"sha256,omitempty"` // of the bytes the service keeps
	Name      string       `json:"name,omitempty"`   // the final name: the one the HOST passed
	Size      int64        `json:"size"`
	MediaType string       `json:"mediaType,omitempty"`
	Verdict   string       `json:"verdict"`           // ok, or the reason the file is not accepted
	Detail    string       `json:"detail,omitempty"`  // an item of the producer's closed list (docx.field.DDEAUTO); never a name or a word of the file
	Forms     *StagedForms `json:"forms,omitempty"`   // only with an ok verdict, and not for an image
	Checked   string       `json:"checked,omitempty"` // text, partial (a page or part gave no text), or image
}

// StagedForms are the forms of the text of a staged file: only full (the text as it is, decoded and never rendered; hidden text and side text included).
type StagedForms struct {
	Full *string `json:"full"`
}

// StagedVerdicts are the verdicts a staged delivery has.
var StagedVerdicts = []string{"ok", "active_content", "unreadable", "encrypted", "not_allowed", "too_large", "check_timeout", "check_oom", "check_failed"}
