// Package e2e drives the compose topology from outside (deploy/e2e.sh): the HOST image, the real
// idp-mcp registry and gateway, real MCP SDK upstreams and a model endpoint. Nothing is mocked
// inside the containers.
package e2e

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/identity"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/authorization"
	"idp-host/internal/run"
)

type env struct {
	t                       *testing.T
	host, registry, metrics string
	hostTenant, hostSecret  string
	mcpTenant, mcpSecret    string
	modelName               string
	live                    bool
	http                    *http.Client
}

func setup(t *testing.T) *env {
	e := &env{t: t, host: os.Getenv("IDP_E2E_HOST"), registry: os.Getenv("IDP_E2E_REGISTRY"), metrics: os.Getenv("IDP_E2E_METRICS"),
		hostTenant: os.Getenv("IDP_E2E_HOST_TENANT"), hostSecret: os.Getenv("IDP_E2E_HOST_SECRET"), mcpTenant: os.Getenv("IDP_E2E_MCP_TENANT"),
		mcpSecret: os.Getenv("IDP_E2E_MCP_SECRET"), modelName: os.Getenv("IDP_E2E_MODEL_NAME"), live: os.Getenv("IDP_E2E_MODEL") == "live",
		http: &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: nil}}}
	if e.host == "" || e.hostTenant == "" || e.hostSecret == "" {
		t.Skip("IDP_E2E_HOST not set (deploy/e2e.sh)")
	}
	return e
}

var hostProfile = identity.Profile{Issuer: "idp-host-dev", Audience: "idp-host", TenantClaim: "tenant_id", RolesClaim: "roles"}
var mcpProfile = identity.Profile{Issuer: "idp-mcp-dev", Audience: "idp-mcp-registry", TenantClaim: "tenant_id", RolesClaim: "roles"}

// keycloakClients is what deploy/keycloak/realm.py wrote for the test: user passwords and client secrets.
type keycloakClients struct {
	Users map[string]string `json:"users"`
	App   struct {
		ClientID string `json:"clientId"`
	} `json:"host-app"`
	EER struct {
		ClientID string `json:"clientId"`
		Secret   string `json:"secret"`
	} `json:"eer-intelligence"`
}

func (e *env) keycloak() (string, keycloakClients) {
	raw, err := os.ReadFile(os.Getenv("IDP_E2E_KEYCLOAK_CLIENTS"))
	if err != nil {
		e.t.Fatal(err)
	}
	var c keycloakClients
	_ = json.Unmarshal(raw, &c)
	return os.Getenv("IDP_E2E_KEYCLOAK"), c
}

// token returns a HOST credential for a test identity: an HS256 development token, or in MODE=oidc
// a real Keycloak user's token obtained the way a front end obtains it - the authorization code
// flow with PKCE through Keycloak's login form, as the public client host-app (the users are
// defined in deploy/keycloak/realm.py with the same roles).
func (e *env) token(sub string, roles ...string) string {
	if os.Getenv("IDP_E2E_MODE") != "oidc" {
		tok, err := identity.DevToken([]byte(e.hostSecret), hostProfile, sub, e.hostTenant, roles, time.Hour)
		if err != nil {
			e.t.Fatal(err)
		}
		return tok
	}
	user := map[string]string{"alice": "alice", "bob": "hostapprover", "carol": "alice"}[sub]
	for _, r := range roles {
		if r == authorization.RoleAdmin {
			user = "hostadmin"
		}
	}
	issuer, clients := e.keycloak()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Transport: e.http.Transport, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	vb := make([]byte, 48)
	_, _ = rand.Read(vb)
	verifier := base64.RawURLEncoding.EncodeToString(vb)
	sum := sha256.Sum256([]byte(verifier))
	const redirect = "http://127.0.0.1:18080/callback"
	q := url.Values{"client_id": {clients.App.ClientID}, "response_type": {"code"}, "redirect_uri": {redirect}, "scope": {"openid"},
		"state": {"s1"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	resp, err := c.Get(issuer + "/protocol/openid-connect/auth?" + q.Encode())
	if err != nil {
		e.t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`action="([^"]+login-actions/authenticate[^"]+)"`).FindSubmatch(page)
	if m == nil {
		e.t.Fatalf("no Keycloak login form (HTTP %d): %.300s", resp.StatusCode, page)
	}
	action := strings.ReplaceAll(string(m[1]), "&amp;", "&")
	resp, err = c.PostForm(action, url.Values{"username": {user}, "password": {clients.Users[user]}, "credentialId": {""}})
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	code := ""
	if loc != nil {
		code = loc.Query().Get("code")
	}
	if resp.StatusCode != 302 || code == "" || !strings.HasPrefix(loc.String(), redirect) {
		e.t.Fatalf("login of %s: HTTP %d Location %q", user, resp.StatusCode, resp.Header.Get("Location"))
	}
	return e.tokenEndpoint(c, issuer, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
		"client_id": {clients.App.ClientID}, "code_verifier": {verifier}})
}

// workloadToken is the EER Intelligence worker's credential: OAuth client credentials of the
// confidential client eer-intelligence (ADR-036 D21; D25) - a service account, no user.
func (e *env) workloadToken() string {
	issuer, clients := e.keycloak()
	return e.tokenEndpoint(e.http, issuer, url.Values{"grant_type": {"client_credentials"}, "client_id": {clients.EER.ClientID}, "client_secret": {clients.EER.Secret}})
}

func (e *env) tokenEndpoint(c *http.Client, issuer string, form url.Values) string {
	resp, err := c.PostForm(issuer+"/protocol/openid-connect/token", form)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	body, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(body, &out)
	if out.AccessToken == "" {
		e.t.Fatalf("keycloak token (%s) failed: HTTP %d %s", form.Get("grant_type"), resp.StatusCode, body)
	}
	return out.AccessToken
}

// claimsOf decodes a JWT's payload (no verification: test inspection only).
func claimsOf(tok string) map[string]any {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c map[string]any
	_ = json.Unmarshal(raw, &c)
	return c
}

// subjectOf decodes the sub claim of a JWT (no verification: test inspection only).
func subjectOf(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Sub string `json:"sub"`
	}
	_ = json.Unmarshal(raw, &c)
	return c.Sub
}

func (e *env) mcpToken(sub string, roles ...string) string {
	tok, _ := identity.DevToken([]byte(e.mcpSecret), mcpProfile, sub, e.mcpTenant, roles, time.Hour)
	return tok
}

func (e *env) do(base, tok, method, path string, body any, headers ...string) (int, map[string]any, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, base+path, rd)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := e.http.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, raw
}

func (e *env) api(tok, method, path string, body any, want int, headers ...string) map[string]any {
	e.t.Helper()
	st, out, raw := e.do(e.host, tok, method, path, body, headers...)
	if st != want {
		e.t.Fatalf("%s %s: want %d, got %d %s", method, path, want, st, raw)
	}
	return out
}

func (e *env) sse(tok, path string, body any) ([]string, []map[string]any, http.Header) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", e.host+path, strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := e.http.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("POST %s: %d %s", path, resp.StatusCode, raw)
	}
	var types []string
	var events []map[string]any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var ev map[string]any
		_ = json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ev)
		types = append(types, fmt.Sprint(ev["type"]))
		events = append(events, ev)
	}
	return types, events, resp.Header
}

func (e *env) waitRun(tok, id string, want ...string) map[string]any {
	e.t.Helper()
	var last map[string]any
	for i := 0; i < 300; i++ {
		last = e.api(tok, "GET", "/v1/runs/"+id, nil, 200)
		for _, w := range want {
			if last["status"] == w {
				return last
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.t.Fatalf("run %s never reached %v: %v", id, want, last)
	return nil
}

func TestComposeHost(t *testing.T) {
	e := setup(t)
	adm, apr, usr := e.token("alice", authorization.RoleAdmin), e.token("bob", authorization.RoleApprover), e.token("carol", authorization.RoleUser)
	var results []string
	check := func(id string, ok bool, detail ...any) {
		results = append(results, id)
		if !ok {
			t.Errorf("FAIL %s %v", id, detail)
		}
	}

	st, _, _ := e.do(e.host, "", "GET", "/healthz", nil)
	st2, _, _ := e.do(e.host, "", "GET", "/readyz", nil)
	check("health", st == 200 && st2 == 200, st, st2)
	st, _, _ = e.do(e.host, "", "GET", "/v1/sessions", nil)
	st2, _, _ = e.do(e.host, "nope", "GET", "/v1/sessions", nil)
	check("unauthenticated-denied", st == 401 && st2 == 401, st, st2)
	providers := "[local responses]"
	if e.live {
		providers = "[local]"
	}
	check("providers-listed", fmt.Sprint(e.api(adm, "GET", "/api/v1/providers", nil, 200)["providers"]) == providers)

	def := agent.Definition{Instructions: "You are the IDP e2e agent. Use tools when asked.", Model: agent.ModelProfile{Provider: "local", Model: e.modelName, MaxOutputTokens: 400},
		Tools:        agent.ToolPolicy{Gateway: "edge", Allow: []string{"minimal__sum", "minimal__echo"}},
		Confirmation: agent.ConfirmationPolicy{Default: agent.ConfirmAuto, Tools: map[string]string{"minimal__echo": agent.ConfirmConfirm}}}
	e.api(adm, "POST", "/api/v1/agents", map[string]any{"name": "assistant", "displayName": "E2E assistant", "definition": def}, 201)
	rel := e.api(adm, "POST", "/api/v1/agents/assistant/releases", nil, 201)
	e.api(adm, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/approve", nil, 403)
	approved := e.api(apr, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/approve", nil, 200)
	check("release-published-four-eyes", approved["status"] == "APPROVED" && approved["digest"] != nil, approved)

	// AG-UI: a run that needs the real gateway's sum tool
	prompt := "please sum"
	if e.live {
		prompt = "Please use the tool to sum 1 and 2."
	}
	in := map[string]any{"threadId": "e2e-1", "runId": "e2e-run-1", "messages": []map[string]any{{"id": "m1", "role": "user", "content": prompt}}, "tools": []any{}, "context": []any{}}
	types, events, hdr := e.sse(usr, "/ag-ui/agents/assistant", in)
	joined := strings.Join(types, ",")
	var toolName, toolResult string
	for _, ev := range events {
		switch ev["type"] {
		case agui.EventToolCallStart:
			toolName = fmt.Sprint(ev["toolCallName"])
		case agui.EventToolCallResult:
			toolResult = fmt.Sprint(ev["content"])
		}
	}
	check("agui-stream-shape", hdr.Get("X-Run-Id") == "e2e-run-1" && len(types) > 0 && types[0] == agui.EventRunStarted && types[len(types)-1] == agui.EventRunFinished, types)
	check("agui-tool-call-through-gateway", toolName == "minimal__sum" && (e.live || strings.Contains(toolResult, "3")), toolName, toolResult)
	check("agui-text-streamed", strings.Contains(joined, "TEXT_MESSAGE_CONTENT") && strings.Contains(joined, "STEP_FINISHED"), joined)
	r := e.api(usr, "GET", "/v1/runs/e2e-run-1", nil, 200)
	check("run-completed-with-release", r["status"] == run.StatusCompleted && r["releaseDigest"] == approved["digest"] && r["stepCount"] == 2.0, r)
	msgs := e.api(usr, "GET", "/v1/threads/e2e-1/messages", nil, 200)["messages"].([]any)
	check("thread-has-conversation", len(msgs) == 4 && msgs[2].(map[string]any)["role"] == "tool" && msgs[3].(map[string]any)["role"] == "assistant", len(msgs))

	// REST: a run whose tool call needs the owner's confirmation
	prompt = "echo this"
	if e.live {
		prompt = "Please use the echo tool with the text hi."
	}
	cr := e.api(usr, "POST", "/v1/agents/assistant/runs", map[string]any{"threadId": "e2e-2", "messages": []map[string]any{{"id": "m1", "role": "user", "content": prompt}}, "tools": []any{}, "context": []any{}}, 202, "Idempotency-Key", "e2e-c1")
	rid := cr["runId"].(string)
	waiting := e.waitRun(usr, rid, run.StatusAwaitingInput, run.StatusCompleted, run.StatusFailed)
	calls := e.api(usr, "GET", "/v1/runs/"+rid+"/tool-calls", nil, 200)["toolCalls"].([]any)
	check("confirmation-requested", waiting["status"] == run.StatusAwaitingInput && len(calls) == 1 && calls[0].(map[string]any)["state"] == run.CallPendingConfirmation, waiting, calls)
	if waiting["status"] == run.StatusAwaitingInput {
		callID := calls[0].(map[string]any)["toolCallId"].(string)
		e.api(adm, "POST", "/v1/runs/"+rid+"/tool-calls/"+callID+"/decide", map[string]any{"decision": "confirm"}, 403) // only the owner
		dec := e.api(usr, "POST", "/v1/runs/"+rid+"/tool-calls/"+callID+"/decide", map[string]any{"decision": "confirm"}, 200)
		done := e.waitRun(usr, rid, run.StatusCompleted, run.StatusFailed)
		msgs = e.api(usr, "GET", "/v1/threads/e2e-2/messages", nil, 200)["messages"].([]any)
		tool := msgs[2].(map[string]any)
		check("confirmed-call-executed", dec["state"] == run.CallConfirmed && done["status"] == run.StatusCompleted && tool["role"] == "tool" && strings.Contains(fmt.Sprint(tool["content"]), "hi"), dec, done, tool)
	}

	// D331 to D333: the second provider, of kind openai-responses: a release with tools and an effort is accepted, its run goes through a tool round trip
	// while it thinks, and the second step gives back what the first one reasoned
	if !e.live {
		thinker := def
		thinker.Model = agent.ModelProfile{Provider: "responses", Model: e.modelName, Effort: "low", MaxOutputTokens: 400}
		e.api(adm, "POST", "/api/v1/agents", map[string]any{"name": "thinker", "displayName": "E2E thinker", "definition": thinker}, 201)
		trel := e.api(adm, "POST", "/api/v1/agents/thinker/releases", nil, 201)
		e.api(apr, "POST", "/api/v1/releases/"+trel["releaseId"].(string)+"/approve", nil, 200)
		types, events, _ := e.sse(usr, "/ag-ui/agents/thinker", map[string]any{"threadId": "e2e-r1", "runId": "e2e-run-r1",
			"messages": []map[string]any{{"id": "m1", "role": "user", "content": "please sum"}}, "tools": []any{}, "context": []any{}})
		var called, result, usage []string
		for _, ev := range events {
			switch ev["type"] {
			case agui.EventToolCallStart:
				called = append(called, fmt.Sprint(ev["toolCallName"]))
			case agui.EventToolCallResult:
				result = append(result, fmt.Sprint(ev["content"]))
			case agui.EventCustom:
				if v, _ := ev["value"].(map[string]any); ev["name"] == agui.CustomUsage {
					prompt, _ := v["promptTokens"].(float64)
					usage = append(usage, fmt.Sprintf("%v/%v/items %d", v["provider"], v["effortApplied"], int(prompt)%10)) // the double's count of the input ends in the number of items it was given back
				}
			}
		}
		check("responses-tool-round-trip", len(called) == 1 && called[0] == "minimal__sum" && len(result) == 1 && strings.Contains(result[0], "3") && types[len(types)-1] == agui.EventRunFinished, types, called, result)
		check("responses-reasoning-given-back", strings.Join(usage, ", ") == "responses/low/items 0, responses/low/items 1", usage)
	}

	// MODE=oidc: the EER worker's workload identity (client credentials, no user) is a host-user of the
	// tenant and can run an agent turn in caller mode (ADR-036); the user's token came through PKCE
	if os.Getenv("IDP_E2E_MODE") == "oidc" {
		uc := claimsOf(usr)
		roles := fmt.Sprint(uc["roles"])
		check("user-login-authorization-code-pkce", uc["azp"] == "host-app" && uc["tenant_id"] == e.hostTenant && strings.Contains(roles, "host-user") && strings.Contains(roles, "operator"), uc["azp"], uc["tenant_id"], uc["roles"])
		wt := e.workloadToken()
		wc := claimsOf(wt)
		check("workload-token-claims", wc["azp"] == "eer-intelligence" && wc["tenant_id"] == e.hostTenant && fmt.Sprint(wc["roles"]) == "[host-user]" && wc["preferred_username"] == "service-account-eer-intelligence", wc)
		wr := e.api(wt, "POST", "/v1/agents/assistant/runs", map[string]any{"threadId": "e2e-eer-1", "messages": []map[string]any{{"id": "m1", "role": "user", "content": "hello from eer"}},
			"tools": []map[string]any{{"name": "calculator_add", "description": "add", "parameters": map[string]any{"type": "object"}}}, "context": []any{},
			"forwardedProps": map[string]any{"idp.host/toolExecution": "caller", "idp.host/releaseDigest": approved["digest"], "idp.host/executionRef": "execution:e2e"}}, 202, "Idempotency-Key", "e2e-eer-1")
		wdone := e.waitRun(wt, wr["runId"].(string), run.StatusCompleted, run.StatusFailed)
		check("workload-caller-mode-run", wdone["status"] == run.StatusCompleted && wdone["executionRef"] == "execution:e2e" && wdone["stepCount"] == 1.0 && wdone["owner"] == subjectOf(wt), wdone)
		st, _, _ := e.do(e.host, wt, "GET", "/api/v1/agents", nil)
		check("workload-is-not-admin", st == 403, st)
	}

	// the gateway audited the HOST's calls: under its service identity (static key), or - with
	// delegation - under the USER's identity with the HOST recorded as the actor (records ship in batches)
	if e.registry != "" && e.mcpSecret != "" {
		subject, actor := "svc-host", ""
		if os.Getenv("IDP_E2E_MODE") == "oidc" {
			subject, actor = subjectOf(usr), "idp-host"
		}
		want := func(tool string) string { return tool + "/" + subject + "/" + actor + "/ALLOW" }
		var st int
		seen := map[string]bool{}
		for i := 0; i < 50 && !(seen[want("minimal__sum")] && seen[want("minimal__echo")]); i++ {
			var inv map[string]any
			st, inv, _ = e.do(e.registry, e.mcpToken("bob", "reviewer"), "GET", "/api/v1/invocations", nil)
			if st == 200 {
				for _, it := range inv["items"].([]any) {
					m := it.(map[string]any)
					act, _ := m["actor"].(string)
					seen[fmt.Sprint(m["tool"])+"/"+fmt.Sprint(m["subject"])+"/"+act+"/"+fmt.Sprint(m["decision"])] = true
				}
			}
			time.Sleep(300 * time.Millisecond)
		}
		check("gateway-audited-host-calls", st == 200 && seen[want("minimal__sum")] && seen[want("minimal__echo")], st, subject, actor, seen)
	}
	// each process exposes its own metrics: the API its HTTP counters, the worker its runs and model steps
	fetch := func(u string) string {
		resp, err := e.http.Get(u)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if e.metrics != "" {
		body := fetch(e.metrics)
		check("api-metrics-exposed", strings.Contains(body, "idp_host_http_requests_total") && !strings.Contains(body, "carol"), len(body))
	}
	if wm := os.Getenv("IDP_E2E_WORKER_METRICS"); wm != "" {
		body := fetch(wm)
		check("worker-metrics-exposed", strings.Contains(body, "idp_host_runs_finished_total") && strings.Contains(body, "idp_host_model_steps_total") &&
			strings.Contains(body, "idp_host_tool_calls_total") && !strings.Contains(body, "carol"), len(body))
	}
	t.Logf("compose end-to-end: %d checks", len(results))
}
