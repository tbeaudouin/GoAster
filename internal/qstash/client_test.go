package qstash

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
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"goaster/internal/diagnostics"
)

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
			r.Header.Set("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="https://mcp.upstash.com/.well-known/oauth-protected-resource/mcp"`)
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
	err := signIn(context.Background(), home, 42, backend, func(_ context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		u, err := url.Parse(args.URL)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		state = q.Get("state")
		if u.Host != "clerk.upstash.com" || state == "" || q.Get("code_challenge_method") != "S256" ||
			q.Get("resource") != resource || !strings.Contains(q.Get("scope"), "offline_access") {
			t.Error("incorrect authorization URL")
		}
		return &auth.AuthorizationResult{Code: "synthetic-code", State: state, Iss: issuer}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(credentialPath(home))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential file is not private")
	}
	if _, err := loadAccessToken(context.Background(), home, 43, backend); !errors.Is(err, ErrSignIn) || calls["/oauth/token"] != 1 {
		t.Fatal("wrong owner accessed token")
	}
	data, err := os.ReadFile(credentialPath(home))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "EXPIRY=") {
			lines[i] = "EXPIRY=2020-01-01T00:00:00Z"
		}
	}
	if err := os.WriteFile(credentialPath(home), []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	access, err := loadAccessToken(context.Background(), home, 42, backend)
	if err != nil || access != "new-synthetic-access" || calls["/oauth/token"] != 2 {
		t.Fatalf("refresh failed: %v", err)
	}
	access, err = loadAccessToken(context.Background(), home, 42, backend)
	if err != nil || access != "new-synthetic-access" || calls["/oauth/token"] != 2 {
		t.Fatal("refresh was not saved")
	}
}

func TestListAllowsOnlyQStashAndProjectsSafeFields(t *testing.T) {
	var methods []string
	base := transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != schedulesEndpoint || req.Method != "POST" || req.Header.Get("Authorization") != "Bearer synthetic-access" {
			t.Error("unexpected destination, method or auth")
		}
		var msg struct {
			Method string
			ID     json.RawMessage
			Params struct {
				Name      string
				Arguments map[string]string
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			return nil, err
		}
		methods = append(methods, msg.Method)
		var result string
		switch msg.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`
		case "notifications/initialized":
			return response(202, ""), nil
		case "tools/call":
			if msg.Params.Name != scheduleTool || len(msg.Params.Arguments) != 1 || msg.Params.Arguments["region"] != "eu" {
				t.Error("unexpected tool call")
			}
			result = `{"structuredContent":{"schedules":[{"scheduleId":"scd_1","cron":"0 * * * *","isPaused":true,"body":"private_body","header":{"Authorization":["private_header"]},"destination":"private_destination"}]}}`
		default:
			return nil, errors.New("unexpected MCP method")
		}
		return response(200, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)), nil
	})
	schedules, err := list(context.Background(), "eu", "synthetic-access", base)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(schedules)
	if len(methods) != 3 || string(payload) != `[{"scheduleId":"scd_1","cron":"0 * * * *","isPaused":true}]` {
		t.Fatal("unexpected schedule projection")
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
	_, err := list(context.Background(), "eu", "private-token", base)
	if err == nil || visits != 1 {
		t.Fatal("redirect followed or failure ignored")
	}
	LogFailure("qstash.list_schedules", err)
	if line := out.String(); strings.Count(line, "ERROR") != 1 || !strings.Contains(line, `status="302"`) || !strings.Contains(line, `qstash_stage="mcp_connect"`) || strings.Contains(line, "private") {
		t.Fatalf("unexpected diagnostic: %s", line)
	}
	for _, data := range []string{`null`, `{}`, `{"schedules":null}`, `[{"scheduleId":"unsafe/path","cron":"* * * * *"}]`, strings.Repeat(" ", maxResponse)} {
		if _, err := decodeSchedules([]byte(data)); err == nil {
			t.Error("invalid data accepted")
		}
	}
	for _, data := range []string{`[]`, `{"schedules":[]}`} {
		if list, err := decodeSchedules([]byte(data)); err != nil || list == nil || len(list) != 0 {
			t.Error("valid empty array rejected")
		}
	}
}

func TestCallbackRejectsWrongStateHostAndIssuer(t *testing.T) {
	accepted := make(chan callback, 1)
	handler := callbackHandler(accepted, "valid-state")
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
