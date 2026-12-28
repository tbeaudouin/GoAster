package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"goaster/internal/publicnet"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"goaster/internal/diagnostics"
	"goaster/internal/localenv"
	"golang.org/x/oauth2"
)

var ErrSignIn = errors.New("MCP sign-in is required")

type failure struct {
	stage string
	cause error
}

func (e failure) Error() string { return "MCP " + e.stage + " failed" }
func (e failure) Unwrap() error { return e.cause }
func (e failure) DiagnosticFields() []diagnostics.Field {
	return []diagnostics.Field{{Key: "mcp_stage", Value: e.stage}}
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

func (e httpFailure) Error() string { return "MCP HTTP request failed" }

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type limitedBody struct {
	io.Reader
	io.Closer
}

// The exact destination and method are locally provisioned, never read from chat or discovery.
func newHTTPClient(base http.RoundTripper, server Server, mcpOnly bool, accessToken string) http.Client {
	return http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: transport(func(req *http.Request) (*http.Response, error) {
			target := req.URL.String()
			o := server.OAuth
			if mcpOnly {
				if target != server.Endpoint || req.Method != http.MethodPost && req.Method != http.MethodDelete {
					return nil, errors.New("unexpected MCP destination or method")
				}
				req = req.Clone(req.Context())
				if accessToken != "" {
					req.Header.Set("Authorization", "Bearer "+accessToken)
				}
			} else {
				switch req.Method + " " + target {
				case "GET " + o.Resource, "GET " + o.ResourceMetadata, "GET " + o.IssuerMetadata, "POST " + o.Registration, "POST " + o.Token:
				default:
					return nil, errors.New("unexpected MCP OAuth destination or method")
				}
			}
			res, err := base.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if res.StatusCode >= 300 && !(target == o.Resource && !mcpOnly && res.StatusCode == http.StatusUnauthorized) && !(target == o.Token && !mcpOnly && res.StatusCode >= 400) && !(mcpOnly && req.Method == http.MethodDelete && res.StatusCode == http.StatusMethodNotAllowed) {
				status := httpFailure{res.StatusCode}
				if mcpOnly && server.OAuth.Resource != "" && res.StatusCode == http.StatusUnauthorized {
					return nil, errors.Join(ErrSignIn, status, res.Body.Close())
				}
				return nil, errors.Join(status, res.Body.Close())
			}
			if res.ContentLength > maxResponse {
				return nil, errors.Join(errors.New("MCP HTTP response exceeds limit"), res.Body.Close())
			}
			res.Body = limitedBody{Reader: limitBody(res.Body), Closer: res.Body}
			return res, nil
		}),
	}
}

func limitBody(source io.Reader) io.Reader {
	limited := io.LimitedReader{R: source, N: maxResponse}
	return readerFunc(func(buf []byte) (int, error) {
		if limited.N > 0 {
			return limited.Read(buf)
		}
		var extra [1]byte
		n, err := source.Read(extra[:])
		if n > 0 {
			return 0, errors.New("MCP HTTP response exceeds limit")
		}
		return 0, err
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(buf []byte) (int, error) { return f(buf) }

func directTransport() http.RoundTripper {
	dialer := net.Dialer{}
	return &http.Transport{DialContext: publicnet.DialContext(12*time.Second, net.DefaultResolver.LookupNetIP, dialer.DialContext),
		ResponseHeaderTimeout: 10 * time.Second, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 16}
}

func credentialValues(server Server, owner int64, clientID string, token oauth2.Token) map[string]string {
	return map[string]string{
		"BINDING": server.credentialBinding(), "OWNER": strconv.FormatInt(owner, 10), "CLIENT_ID": clientID, "ACCESS_TOKEN": token.AccessToken,
		"REFRESH_TOKEN": token.RefreshToken, "EXPIRY": token.Expiry.UTC().Format(time.RFC3339Nano),
	}
}

// NewCaller resolves locally approved tools and validates data before and after each call.
func NewCaller(home string) func(context.Context, int64, string, string, json.RawMessage) (string, error) {
	return newCaller(home, directTransport())
}

func newCaller(home string, base http.RoundTripper) func(context.Context, int64, string, string, json.RawMessage) (string, error) {
	var mu sync.Mutex
	return func(ctx context.Context, owner int64, name, alias string, input json.RawMessage) (string, error) {
		server, err := LoadServer(home, name)
		if err != nil {
			return "", err
		}
		tool, ok := server.Tools[alias]
		if !ok {
			return "", ErrNotConfigured
		}
		args, err := tool.validateInput(input)
		if err != nil {
			return "", err
		}
		var access string
		if server.OAuth.Resource != "" {
			access, err = func() (string, error) {
				mu.Lock()
				defer mu.Unlock()
				if err := ctx.Err(); err != nil {
					return "", err
				}
				return loadAccessToken(ctx, home, name, server, owner, base)
			}()
			if err != nil {
				return "", err
			}
		}
		return call(ctx, server, tool, args, access, base)
	}
}

func loadAccessToken(ctx context.Context, home, name string, server Server, owner int64, base http.RoundTripper) (string, error) {
	store := localenv.NewStoreAt(credentialPath(home, name))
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
	if savedOwner != owner || values["BINDING"] != server.credentialBinding() {
		return "", ErrSignIn
	}
	expiry, err := time.Parse(time.RFC3339Nano, values["EXPIRY"])
	if err != nil {
		return "", failure{"decode_credentials", err}
	}
	if values["ACCESS_TOKEN"] == "" || values["REFRESH_TOKEN"] == "" || values["CLIENT_ID"] == "" || expiry.IsZero() {
		return "", failure{"decode_credentials", errors.New("incomplete MCP credentials")}
	}
	token := oauth2.Token{AccessToken: values["ACCESS_TOKEN"], RefreshToken: values["REFRESH_TOKEN"], Expiry: expiry, TokenType: "Bearer"}
	if token.Valid() {
		return token.AccessToken, nil
	}
	client := newHTTPClient(base, server, false, "")
	config := oauth2.Config{ClientID: values["CLIENT_ID"], Endpoint: oauth2.Endpoint{TokenURL: server.OAuth.Token, AuthStyle: oauth2.AuthStyleInParams}}
	fresh, err := config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, &client), &token).Token()
	if err != nil {
		var retrieveErr *oauth2.RetrieveError
		if errors.As(err, &retrieveErr) && retrieveErr.ErrorCode == "invalid_grant" {
			return "", failure{"refresh_credentials", errors.Join(ErrSignIn, err)}
		}
		return "", failure{"refresh_credentials", err}
	}
	if !fresh.Valid() || fresh.RefreshToken == "" || fresh.Expiry.IsZero() || fresh.Type() != "Bearer" {
		return "", failure{"refresh_credentials", errors.New("incomplete MCP refresh response")}
	}
	if err := store.Save(credentialValues(server, owner, config.ClientID, *fresh)); err != nil {
		return "", failure{"save_credentials", err}
	}
	return fresh.AccessToken, nil
}

func call(ctx context.Context, server Server, tool Tool, args map[string]any, accessToken string, base http.RoundTripper) (_ string, err error) {
	client := newHTTPClient(base, server, true, accessToken)
	sdk := mcp.NewClient(&mcp.Implementation{Name: "GoAster", Version: "1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}, Logger: slog.New(slog.DiscardHandler)})
	session, err := sdk.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.Endpoint, HTTPClient: &client, DisableStandaloneSSE: true, MaxRetries: -1, MaxEventSize: maxResponse}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		return "", failure{"mcp_connect", err}
	}
	defer func() {
		if closeErr := session.Close(); closeErr != nil {
			err = errors.Join(err, failure{"mcp_close", closeErr})
		}
	}()
	// Only legacy Streamable HTTP sessions are supported. Newer SDK protocol
	// modes can rediscover tools and retry calls, which this integration avoids.
	if initialized := session.InitializeResult(); initialized == nil || initialized.ProtocolVersion > "2025-11-25" {
		return "", failure{"mcp_connect", errors.New("unsupported MCP protocol version")}
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: args})
	if err != nil {
		return "", failure{"mcp_call", err}
	}
	if result == nil || result.IsError || result.NeedsInput() {
		return "", failure{"mcp_call", errors.New("MCP tool did not return a usable result")}
	}
	data, err := resultData(*result)
	if err != nil {
		return "", failure{"mcp_output", err}
	}
	projected, err := tool.Output.project(data)
	if err != nil {
		return "", failure{"mcp_output", err}
	}
	return projected, nil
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
	return nil, errors.New("unexpected MCP response content")
}
