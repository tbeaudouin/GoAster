package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"goaster/internal/diagnostics"
)

const resource = "https://service.example/mcp"
const issuer = "https://account.example"
const tokenEndpoint = issuer + "/oauth/token"
const schedulesEndpoint = resource + "?scope=events"
const scheduleTool = "test_event_list"

func sampleTool() Tool {
	return Tool{Name: scheduleTool, Input: json.RawMessage(`{"type":"object","properties":{"region":{"enum":["eu","us"]}},"required":["region"],"additionalProperties":false}`), Output: Output{Mode: "array", ArrayKey: "items", Fields: map[string]Field{
		"id": {Type: "string", Pattern: `[A-Za-z0-9_-]{1,32}`}, "active": {Type: "boolean"},
	}}}
}

func sampleServer() Server {
	return Server{Endpoint: schedulesEndpoint, OAuth: OAuth{Resource: resource, ResourceMetadata: "https://service.example/.well-known/oauth-protected-resource/mcp", Issuer: issuer, IssuerMetadata: issuer + "/.well-known/oauth-authorization-server", Registration: issuer + "/oauth/register", Authorization: issuer + "/oauth/authorize", Token: tokenEndpoint, Scopes: []string{"openid", "email", "profile"}}, Tools: map[string]Tool{"list-events": sampleTool()}}
}

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestLoginAndRefresh(t *testing.T) {
	home := t.TempDir()
	var state string
	calls := map[string]int{}
	backend := transport(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		calls[path]++
		switch path {
		case "/mcp":
			r := response(401, `{}`)
			r.Header.Set("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="https://service.example/.well-known/oauth-protected-resource/mcp"`)
			return r, nil
		case "/.well-known/oauth-protected-resource/mcp":
			return response(200, `{"resource":"`+resource+`","authorization_servers":["`+issuer+`"],"scopes_supported":["openid","email","profile","offline_access"]}`), nil
		case "/.well-known/oauth-authorization-server":
			return response(200, `{"issuer":"`+issuer+`","authorization_endpoint":"`+issuer+`/oauth/authorize","token_endpoint":"`+tokenEndpoint+`","registration_endpoint":"`+issuer+`/oauth/register","response_types_supported":["code"],"code_challenge_methods_supported":["S256"],"scopes_supported":["openid","email","profile","offline_access"],"authorization_response_iss_parameter_supported":true}`), nil
		case "/oauth/register":
			data, err := io.ReadAll(req.Body)
			if err != nil || !bytes.Contains(data, []byte(`"token_endpoint_auth_method":"none"`)) || !bytes.Contains(data, []byte(redirectURL)) {
				t.Error("incorrect registration")
			}
			return response(201, `{"client_id":"synthetic-client","token_endpoint_auth_method":"none","redirect_uris":["`+redirectURL+`"]}`), nil
		case "/oauth/token":
			if err := req.ParseForm(); err != nil || req.Form.Get("client_id") != "synthetic-client" || req.Header.Get("Authorization") != "" {
				t.Error("incorrect token request")
			}
			if req.Form.Get("grant_type") == "authorization_code" {
				if req.Form.Get("code") != "synthetic-code" || req.Form.Get("code_verifier") == "" || req.Form.Get("resource") != resource {
					t.Error("missing code binding")
				}
				return response(200, `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600}`), nil
			}
			if req.Form.Get("grant_type") != "refresh_token" || req.Form.Get("refresh_token") != "synthetic-refresh" {
				t.Error("incorrect refresh")
			}
			return response(200, `{"access_token":"new-synthetic-access","refresh_token":"new-synthetic-refresh","token_type":"Bearer","expires_in":3600}`), nil
		default:
			return nil, errors.New("unexpected request")
		}
	})
	err := signIn(context.Background(), home, "example", sampleServer(), 42, backend, func(_ context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		u, err := url.Parse(args.URL)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		state = q.Get("state")
		if u.Host != "account.example" || state == "" || q.Get("code_challenge_method") != "S256" ||
			q.Get("resource") != resource || !strings.Contains(q.Get("scope"), "offline_access") {
			t.Error("incorrect authorization URL")
		}
		return &auth.AuthorizationResult{Code: "synthetic-code", State: state, Iss: issuer}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(credentialPath(home, "example"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential file is not private")
	}
	if _, err := loadAccessToken(context.Background(), home, "example", sampleServer(), 43, backend); !errors.Is(err, ErrSignIn) || calls["/oauth/token"] != 1 {
		t.Fatal("wrong owner accessed token")
	}
	changed := sampleServer()
	changed.Endpoint = resource + "?scope=other"
	if _, err := loadAccessToken(context.Background(), home, "example", changed, 42, backend); !errors.Is(err, ErrSignIn) || calls["/oauth/token"] != 1 {
		t.Fatal("changed endpoint accessed token")
	}
	data, err := os.ReadFile(credentialPath(home, "example"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "EXPIRY=") {
			lines[i] = "EXPIRY=2020-01-01T00:00:00Z"
		}
	}
	if err := os.WriteFile(credentialPath(home, "example"), []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	access, err := loadAccessToken(context.Background(), home, "example", sampleServer(), 42, backend)
	if err != nil || access != "new-synthetic-access" || calls["/oauth/token"] != 2 {
		t.Fatalf("refresh failed: %v", err)
	}
	access, err = loadAccessToken(context.Background(), home, "example", sampleServer(), 42, backend)
	if err != nil || access != "new-synthetic-access" || calls["/oauth/token"] != 2 {
		t.Fatal("refresh was not saved")
	}
}

func TestGenericProfilesUseSameCaller(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".goaster")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	first := sampleServer()
	first.OAuth = OAuth{}
	second := Server{Endpoint: "https://other.example/mcp", Tools: map[string]Tool{"get-status": {Name: "health", Input: json.RawMessage(`{"type":"object","maxProperties":0}`), Output: Output{Mode: "object", Fields: map[string]Field{"ok": {Type: "boolean"}, "value": {Type: "integer"}}}}}}
	config, err := json.Marshal(map[string]any{"servers": map[string]Server{"events": first, "status": second}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mcp.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
	visits := 0
	base := transport(func(req *http.Request) (*http.Response, error) {
		visits++
		if req.Method != "POST" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected method/auth")
		}
		var msg struct {
			Method string
			ID     json.RawMessage
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			return nil, err
		}
		var result string
		switch msg.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`
		case "notifications/initialized":
			return response(202, ""), nil
		case "tools/call":
			switch req.URL.String() {
			case first.Endpoint:
				if msg.Params.Name != scheduleTool || len(msg.Params.Arguments) != 1 || msg.Params.Arguments["region"] != "eu" {
					t.Error("invalid first request")
				}
				result = `{"structuredContent":{"items":[{"id":"evt_1","active":true,"private":"DO_NOT_LEAK"}]}}`
			case second.Endpoint:
				if msg.Params.Name != "health" || len(msg.Params.Arguments) != 0 {
					t.Error("invalid second request")
				}
				result = `{"content":[{"type":"text","text":"{\"ok\":true,\"value\":42,\"private\":\"DO_NOT_LEAK\"}"}]}`
			default:
				t.Error("unexpected destination")
				return nil, errors.New("unexpected destination")
			}
		default:
			return nil, errors.New("unexpected MCP method")
		}
		return response(200, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)), nil
	})
	invoke := newCaller(home, base)
	for _, tc := range []struct{ server, alias, input, want string }{
		{"events", "list-events", `{"region":"eu"}`, `{"count":1,"items":[{"active":true,"id":"evt_1"}]}`},
		{"status", "get-status", `{}`, `{"ok":true,"value":42}`},
	} {
		out, err := invoke(context.Background(), 42, tc.server, tc.alias, json.RawMessage(tc.input))
		if err != nil || out != tc.want {
			t.Fatalf("unexpected result %q: %v", out, err)
		}
	}
	for _, tc := range []struct {
		server, alias, input string
		want                 error
	}{
		{"events", "mutate", `{}`, ErrNotConfigured}, {"https://other.example", "list-events", `{}`, ErrNotConfigured},
		{"events", "list-events", `{"region":"eu","secret":"dummy"}`, ErrInvalidArguments},
		{"events", "list-events", `{"region":"unknown"}`, ErrInvalidArguments},
	} {
		if _, err := invoke(context.Background(), 42, tc.server, tc.alias, json.RawMessage(tc.input)); !errors.Is(err, tc.want) {
			t.Fatalf("expected %v, got %v", tc.want, err)
		}
	}
	if visits != 6 {
		t.Fatalf("unexpected network request count: %d", visits)
	}
}

func TestFailuresAreBoundedAndRedacted(t *testing.T) {
	var out bytes.Buffer
	defer diagnostics.SetOutput(&out)()
	visits := 0
	base := transport(func(req *http.Request) (*http.Response, error) {
		visits++
		res := response(302, `private-provider-body`)
		res.Header.Set("Location", "https://unrelated.invalid/?secret=private")
		return res, nil
	})
	_, err := call(context.Background(), sampleServer(), sampleTool(), map[string]any{"region": "eu"}, "private-token", base)
	if err == nil || visits != 1 {
		t.Fatal("redirect followed or failure ignored")
	}
	LogFailure("mcp.call", err)
	if line := out.String(); strings.Count(line, "ERROR") != 1 || !strings.Contains(line, `status="302"`) || !strings.Contains(line, `mcp_stage="mcp_connect"`) || strings.Contains(line, "private") {
		t.Fatalf("unexpected diagnostic: %s", line)
	}
	for _, data := range []string{`null`, `{}`, `{"items":null}`, `[{"id":"unsafe/path","active":true}]`, strings.Repeat(" ", maxResponse)} {
		if _, err := sampleTool().Output.project([]byte(data)); err == nil {
			t.Error("invalid data accepted")
		}
	}
	for _, data := range []string{`[]`, `{"items":[]}`} {
		if list, err := sampleTool().Output.project([]byte(data)); err != nil || list != `{"count":0,"items":[]}` {
			t.Error("valid empty array rejected")
		}
	}
}

func TestCallbackRejectsWrongStateHostAndIssuer(t *testing.T) {
	accepted := make(chan callback, 1)
	handler := callbackHandler(accepted, "valid-state", issuer)
	for _, tc := range []struct {
		host, state, iss string
		code             int
	}{
		{"invalid.invalid", "valid-state", issuer, 400}, {callbackAddress, "wrong-state", issuer, 400},
		{callbackAddress, "valid-state", "https://wrong.invalid", 400}, {callbackAddress, "valid-state", issuer, 200},
		{callbackAddress, "valid-state", issuer, 409},
	} {
		query := url.Values{"state": {tc.state}, "iss": {tc.iss}, "code": {"sensitive-code"}}
		req := httptest.NewRequest("GET", "http://"+tc.host+callbackPath+"?"+query.Encode(), nil)
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != tc.code || strings.Contains(w.Body.String(), "sensitive-code") || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("unsafe or unexpected callback response %d", w.Code)
		}
	}
	if got := <-accepted; got.code != "sensitive-code" {
		t.Error("valid callback not delivered")
	}
}

func TestQStashProfile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".goaster")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../../config/mcp/upstash-qstash.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "mcp.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	server, err := LoadServer(home, "upstash-qstash")
	if err != nil {
		t.Fatal(err)
	}
	if len(server.Tools) != 1 {
		t.Fatal("unexpected QStash capabilities")
	}
	tool, ok := server.Tools["list-schedules"]
	if !ok || tool.Name != "qstash_list_schedules" {
		t.Fatal("wrong QStash tool")
	}
	if _, err := tool.validateInput(json.RawMessage(`{"region":"us"}`)); err != nil {
		t.Fatal(err)
	}
	result, err := tool.Output.project([]byte(`{"schedules":[{"scheduleId":"scd_1","cron":"0 * * * *","isPaused":true,"destination":"DO_NOT_LEAK","body":"DO_NOT_LEAK","headers":{"Authorization":"DO_NOT_LEAK"}}]}`))
	if err != nil || result != `{"count":1,"items":[{"cron":"0 * * * *","isPaused":true,"scheduleId":"scd_1"}]}` {
		t.Fatalf("unexpected result %q: %v", result, err)
	}
}

func TestMCPTransportNeverReplaysTool(t *testing.T) {
	calls := 0
	server := sampleServer()
	base := transport(func(req *http.Request) (*http.Response, error) {
		var msg struct {
			Method string
			ID     json.RawMessage
		}
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			return nil, err
		}
		switch msg.Method {
		case "initialize":
			return response(200, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`, msg.ID)), nil
		case "notifications/initialized":
			return response(202, ""), nil
		case "tools/call":
			calls++
			return response(401, "SENSITIVE_BODY"), nil
		default:
			t.Errorf("unexpected MCP request: %s", msg.Method)
			return nil, errors.New("unexpected request")
		}
	})
	_, err := call(context.Background(), server, sampleTool(), map[string]any{"region": "eu"}, "SENSITIVE_TOKEN", base)
	if !errors.Is(err, ErrSignIn) || calls != 1 {
		t.Fatalf("unexpected calls or auth outcome: %d %v", calls, err)
	}
}

func TestMCPConfigRejectsUnsafeEndpointsAndFiles(t *testing.T) {
	for _, path := range []string{"http://example.org/mcp", "https://localhost/mcp", "https://127.0.0.1/mcp", "https://169.254.169.254/mcp", "https://name:secret@example.org/mcp", "https://example.org:8080/mcp", "https://example.org/#path"} {
		if _, err := endpoint(path); err == nil {
			t.Error("unsafe endpoint accepted")
		}
	}
	home := t.TempDir()
	root := filepath.Join(home, ".goaster")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "mcp.json")
	if err := os.Symlink(filepath.Join(home, "unused"), config); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServer(home, "example"); err == nil || errors.Is(err, ErrNotConfigured) {
		t.Fatal("symlink not rejected")
	}
}
