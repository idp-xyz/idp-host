package run

import (
	"errors"
	"time"

	"idp-host/internal/agui"
)

// A member's message taken in while a run is in progress (ADR-0001 D400-D405).

// The bounds of what a member may say to one run (D400).
const (
	MaxMessages          = 20    // of a run in all, delivered or not
	MaxMessageCharacters = 16000 // of one message
)

// The states of a run message. Undelivered is not written anywhere: it is a message that still waits when its run has ended (D404).
const (
	MessageWaiting     = "waiting"
	MessageDelivered   = "delivered"
	MessageUndelivered = "undelivered"
)

// ErrMessagesWaiting is what the end of a run answers when the run may go on and messages of the member wait for its next step (D403). Nothing was written.
var ErrMessagesWaiting = errors.New("messages of the member wait for the run")

// RunMessage is what the API answers for a member's message (contract RunMessage).
type RunMessage struct {
	MessageID string    `json:"messageId"`
	RunID     string    `json:"runId"`
	State     string    `json:"state"`
	Step      int       `json:"step,omitempty"` // the step that was given it, once it is delivered
	CreatedAt time.Time `json:"createdAt"`
}

// UndeliveredMessage is a message that no step of the run was given before the run ended (D404).
type UndeliveredMessage struct {
	MessageID string    `json:"messageId"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"createdAt"`
}

// StepStart is what the start of a step gives the worker.
type StepStart struct {
	Step     int
	Messages []agui.Message // the member's messages that this step delivered, as they are on the thread now (D401)
	// Closing says that the step is the run's closing step (D412): the ceiling over its tree is reached, the run has delegated, and it writes its answer without tools.
	Closing bool
	// Answered says that a worker which died before it ended the run had made the closing step: its answer is on the thread, no step was started, and nothing was delivered.
	Answered bool
}
