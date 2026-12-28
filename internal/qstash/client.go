// Package qstash connects only to Upstash's hosted QStash schedule-list tool.
package qstash

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"goaster/internal/diagnostics"
	"goaster/internal/localenv"
	"golang.org/x/oauth2"
)

const (
	resource          = "https://mcp.upstash.com/mcp"
	schedulesEndpoint = resource + "?features=qstash"
	issuer            = "https://clerk.upstash.com"
	tokenEndpoint     = issuer + "/oauth/token"
	scheduleTool      = "qstash_list_schedules"
	maxResponse       = 1 << 20
)

var ErrSignIn = errors.New("Upstash sign-in is required")

type failure struct {
	stage string
	cause error
}

func (e failure) Error() string { return "QStash " + e.stage + " failed" }
func (e failure) Unwrap() error { return e.cause }
func (e failure) DiagnosticFields() []diagnostics.Field {
	return []diagnostics.Field{{Key: "qstash_stage", Value: e.stage}}
}

// LogFailure uses the repository's bounded diagnostic formatter.
func LogFailure(operation string, err error, extra ...diagnostics.Field) {
	status, code, codeDetail := "absent", "", "absent"
	var hf httpFailure
	var oe *oauth2.RetrieveError
	switch {
	case errors.As(err, &hf):
		status = strconv.Itoa(hf.status)
	case errors.As(err, &oe) && oe.Response != nil:
		status = strconv.Itoa(oe.Response.StatusCode)
		if oe.ErrorCode != "" {
			code = diagnostics.BackendValue(oe.ErrorCode)
			codeDetail = "unrecognized"
			if code != "" {
				codeDetail = "recognized"
			}
		}
	}
	diagnostics.Error(operation, err, append(extra,
		diagnostics.Field{Key: "status", Value: status}, diagnostics.Field{Key: "backend_type_detail", Value: "absent"},
		diagnostics.Field{Key: "backend_code", Value: code}, diagnostics.Field{Key: "backend_code_detail", Value: codeDetail},
		diagnostics.Field{Key: "request_id_detail", Value: "absent"})...)
}

type httpFailure struct{ status int }

func (e httpFailure) Error() string { return "Upstash HTTP request failed" }

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type limitedBody struct {
	io.Reader
	io.Closer
}

// The OAuth client may discover metadata but can only contact the fixed paths
// below. An MCP access token goes only to the scoped MCP endpoint.
func newHTTPClient(base http.RoundTripper, mcpOnly bool, accessToken string) http.Client {
	return http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: transport(func(req *http.Request) (*http.Response, error) {
			target := req.URL.String()
			if mcpOnly {
				if target != schedulesEndpoint || req.Method != http.MethodPost && req.Method != http.MethodDelete {
					return nil, errors.New("unexpected QStash MCP destination or method")
				}
				req = req.Clone(req.Context())
				req.Header.Set("Authorization", "Bearer "+accessToken)
			} else {
				switch req.Method + " " + target {
				case "GET " + resource, "GET https://mcp.upstash.com/.well-known/oauth-protected-resource/mcp",
					"GET " + issuer + "/.well-known/oauth-authorization-server", "POST " + issuer + "/oauth/register", "POST " + tokenEndpoint:
				default:
					return nil, errors.New("unexpected Upstash OAuth destination or method")
				}
			}
			res, err := base.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if res.StatusCode >= 300 && !(target == resource && res.StatusCode == http.StatusUnauthorized) && !(target == tokenEndpoint && res.StatusCode >= 400) {
				status := httpFailure{res.StatusCode}
				if mcpOnly && res.StatusCode == http.StatusUnauthorized {
					return nil, errors.Join(ErrSignIn, status, res.Body.Close())
				}
				return nil, errors.Join(status, res.Body.Close())
			}
			res.Body = limitedBody{Reader: io.LimitReader(res.Body, maxResponse+1), Closer: res.Body}
			return res, nil
		}),
	}
}

func directTransport() http.RoundTripper {
	return &http.Transport{ResponseHeaderTimeout: 10 * time.Second}
}

func credentialPath(home string) string {
	return filepath.Join(home, ".goaster", "qstash-oauth")
}

func credentialValues(owner int64, clientID string, token oauth2.Token) map[string]string {
	return map[string]string{
		"OWNER": strconv.FormatInt(owner, 10), "CLIENT_ID": clientID, "ACCESS_TOKEN": token.AccessToken,
		"REFRESH_TOKEN": token.RefreshToken, "EXPIRY": token.Expiry.UTC().Format(time.RFC3339Nano),
	}
}

// NewLister serializes token refreshes and preserves rotated refresh tokens.
// This dedicated store is never part of /env exports or model context.
func NewLister(home string) func(context.Context, int64, string) ([]Schedule, error) {
	base := directTransport()
	var mu sync.Mutex
	return func(ctx context.Context, owner int64, region string) ([]Schedule, error) {
		if region != "eu" && region != "us" {
			return nil, errors.New("invalid QStash region")
		}
		accessToken, err := func() (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return loadAccessToken(ctx, home, owner, base)
		}()
		if err != nil {
			return nil, err
		}
		return list(ctx, region, accessToken, base)
	}
}

func loadAccessToken(ctx context.Context, home string, owner int64, base http.RoundTripper) (string, error) {
	store := localenv.NewStoreAt(credentialPath(home))
	if err := store.Load(); err != nil {
		return "", failure{"load_credentials", err}
	}
	values := store.Values()
	if len(values) == 0 {
		return "", ErrSignIn
	}
	savedOwner, err := strconv.ParseInt(values["OWNER"], 10, 64)
	if err != nil || savedOwner <= 0 {
		return "", failure{"decode_credentials", errors.Join(errors.New("invalid credential owner"), err)}
	}
	if savedOwner != owner {
		return "", ErrSignIn
	}
	expiry, err := time.Parse(time.RFC3339Nano, values["EXPIRY"])
	if err != nil {
		return "", failure{"decode_credentials", err}
	}
	if values["ACCESS_TOKEN"] == "" || values["REFRESH_TOKEN"] == "" || values["CLIENT_ID"] == "" || expiry.IsZero() {
		return "", failure{"decode_credentials", errors.New("incomplete Upstash credentials")}
	}
	token := oauth2.Token{AccessToken: values["ACCESS_TOKEN"], RefreshToken: values["REFRESH_TOKEN"], Expiry: expiry, TokenType: "Bearer"}
	if token.Valid() {
		return token.AccessToken, nil
	}
	client := newHTTPClient(base, false, "")
	config := oauth2.Config{ClientID: values["CLIENT_ID"], Endpoint: oauth2.Endpoint{TokenURL: tokenEndpoint, AuthStyle: oauth2.AuthStyleInParams}}
	fresh, err := config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, &client), &token).Token()
	if err != nil {
		var retrieveErr *oauth2.RetrieveError
		if errors.As(err, &retrieveErr) && retrieveErr.ErrorCode == "invalid_grant" {
			return "", failure{"refresh_credentials", errors.Join(ErrSignIn, err)}
		}
		return "", failure{"refresh_credentials", err}
	}
	if !fresh.Valid() || fresh.RefreshToken == "" || fresh.Expiry.IsZero() || fresh.Type() != "Bearer" {
		return "", failure{"refresh_credentials", errors.New("incomplete Upstash refresh response")}
	}
	if err := store.Save(credentialValues(owner, config.ClientID, *fresh)); err != nil {
		return "", failure{"save_credentials", err}
	}
	return fresh.AccessToken, nil
}

// Schedule deliberately excludes destination URLs, HTTP headers, callbacks
// and message bodies; those fields may contain credentials or private data.
type Schedule struct {
	ID     string `json:"scheduleId"`
	Cron   string `json:"cron"`
	Paused bool   `json:"isPaused"`
}

// Strict field alphabets also keep untrusted text out of chat and model context.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var safeCron = regexp.MustCompile(`^[A-Za-z0-9*?,/ +_@.\-]{1,160}$`)

func list(ctx context.Context, region, accessToken string, base http.RoundTripper) (_ []Schedule, err error) {
	client := newHTTPClient(base, true, accessToken)
	sdk := mcp.NewClient(&mcp.Implementation{Name: "GoAster QStash", Version: "1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}, Logger: slog.New(slog.DiscardHandler)})
	session, err := sdk.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: schedulesEndpoint, HTTPClient: &client, DisableStandaloneSSE: true, MaxRetries: -1, MaxEventSize: maxResponse,
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		return nil, failure{"mcp_connect", err}
	}
	defer func() {
		if closeErr := session.Close(); closeErr != nil {
			err = errors.Join(err, failure{"mcp_close", closeErr})
		}
	}()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: scheduleTool, Arguments: map[string]string{"region": region}})
	if err != nil {
		return nil, failure{"list_schedules", err}
	}
	if result == nil || result.IsError || result.NeedsInput() {
		return nil, failure{"list_schedules", errors.New("Upstash did not return schedules")}
	}
	data, err := resultData(*result)
	if err != nil {
		return nil, failure{"decode_schedules", err}
	}
	schedules, err := decodeSchedules(data)
	if err != nil {
		return nil, failure{"decode_schedules", err}
	}
	return schedules, nil
}

func resultData(result mcp.CallToolResult) ([]byte, error) {
	if result.StructuredContent != nil {
		return json.Marshal(result.StructuredContent)
	}
	if len(result.Content) == 1 {
		if text, ok := result.Content[0].(*mcp.TextContent); ok {
			return []byte(text.Text), nil
		}
	}
	return nil, errors.New("unexpected QStash response content")
}

func decodeSchedules(data []byte) ([]Schedule, error) {
	if len(data) == 0 || len(data) >= maxResponse {
		return nil, errors.New("invalid QStash response size")
	}
	var schedules []Schedule
	if err := json.Unmarshal(data, &schedules); err != nil {
		var wrapped struct {
			Schedules json.RawMessage `json:"schedules"`
		}
		if wrapperErr := json.Unmarshal(data, &wrapped); wrapperErr != nil {
			return nil, errors.Join(err, wrapperErr)
		}
		if err := json.Unmarshal(wrapped.Schedules, &schedules); err != nil {
			return nil, err
		}
	}
	if schedules == nil {
		return nil, errors.New("QStash response did not contain a schedule array")
	}
	for _, s := range schedules {
		if !safeID.MatchString(s.ID) || !safeCron.MatchString(s.Cron) {
			return nil, errors.New("invalid QStash schedule metadata")
		}
	}
	return schedules, nil
}
