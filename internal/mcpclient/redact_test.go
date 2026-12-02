package mcpclient

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// H6 (design 5.4): the gateway's own words (RPCError.Message) never come out of Error(), which is what reaches logs and failure messages;
// the code does, and the length of what was said.
func TestAnRPCErrorDoesNotPrintTheGatewaysWords(t *testing.T) {
	e := &RPCError{Code: -32000, Message: "no such customer: Mallory Q. Person"}
	got := fmt.Errorf("tools/call: %w", e).Error()
	if strings.Contains(got, "Mallory") || !strings.Contains(got, "-32000") {
		t.Fatalf("%q", got)
	}
	var re *RPCError
	if !errors.As(fmt.Errorf("x: %w", e), &re) || re.Message == "" {
		t.Fatal("the message must stay readable as data for the model's tool error")
	}
}
