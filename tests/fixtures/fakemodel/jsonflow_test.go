package fakemodel

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func chat(t *testing.T, url, user string, stream bool) (string, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": "m", "stream": stream, "messages": []map[string]any{{"role": "user", "content": user}}})
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var text, finish strings.Builder
	if !stream {
		var r struct {
			Choices []struct {
				Message      struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("%s", raw)
		}
		return r.Choices[0].Message.Content, r.Choices[0].FinishReason
	}
	for _, line := range strings.Split(string(raw), "\n") {
		d, ok := strings.CutPrefix(line, "data: ")
		if !ok || d == "[DONE]" {
			continue
		}
		var c struct {
			Choices []struct {
				Delta        struct{ Content string }
				FinishReason *string `json:"finish_reason"`
			}
		}
		if json.Unmarshal([]byte(d), &c) == nil && len(c.Choices) > 0 {
			text.WriteString(c.Choices[0].Delta.Content)
			if c.Choices[0].FinishReason != nil {
				finish.WriteString(*c.Choices[0].FinishReason)
			}
		}
	}
	return text.String(), finish.String()
}

// the json: flow answers exactly the text after "json:" (one optional space stripped), streamed and not
func TestJSONFlowEchoesTheTextByteForByte(t *testing.T) {
	srv := httptest.NewServer(New().Handler())
	defer srv.Close()
	for in, want := range map[string]string{
		`json: {"a":1}`:                     `{"a":1}`,
		`json:{"a":1}`:                      `{"a":1}`,
		"json:  two spaces":                 " two spaces",
		"json: ```json\n{\"a\":1}\n```":     "```json\n{\"a\":1}\n```",
		`json: {"a":1,"a":2}`:               `{"a":1,"a":2}`,
		"json: plain words, no JSON at all": "plain words, no JSON at all",
		`json: {"n":5.0,"s":"\u0000"}`:      `{"n":5.0,"s":"\u0000"}`,
	} {
		for _, stream := range []bool{false, true} {
			got, finish := chat(t, srv.URL, in, stream)
			if got != want || finish != "stop" {
				t.Errorf("%q stream=%v: %q finish %q, want %q", in, stream, got, finish, want)
			}
		}
	}
	if got, _ := chat(t, srv.URL, "hello json: x", false); got != "Echo: hello json: x" {
		t.Errorf("only a message that starts with json: is the flow: %q", got)
	}
}

func TestBodyLogIsOptInAndCapped(t *testing.T) {
	var out bytes.Buffer
	LogOut = &out
	defer func() { LogOut = os.Stdout }()
	srv := httptest.NewServer(New().Handler())
	defer srv.Close()
	chat(t, srv.URL, "json: x", false)
	if out.Len() != 0 {
		t.Fatalf("logged with the variable unset: %q", out.String())
	}
	t.Setenv(BodyLogEnv, "0")
	chat(t, srv.URL, "json: x", false)
	if out.Len() != 0 {
		t.Fatalf("logged with the variable 0: %q", out.String())
	}
	t.Setenv(BodyLogEnv, "1")
	chat(t, srv.URL, "json: x", true)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "request-body {") || !strings.Contains(lines[0], `"content":"json: x"`) {
		t.Fatalf("%q", out.String())
	}
	out.Reset()
	chat(t, srv.URL, "json: "+strings.Repeat("a", MaxLoggedBody), false)
	if s := out.String(); !strings.HasPrefix(s, "request-body-truncated ") || !strings.HasSuffix(s, " bytes\n") || len(s) > 100 {
		t.Fatalf("%q", s[:min(len(s), 100)])
	}
}
