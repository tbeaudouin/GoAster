package mcpclient

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"time"

	"goaster/internal/localenv"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const callbackAddress = "127.0.0.1:36783"
const callbackPath = "/mcp/callback"
const redirectURL = "http://" + callbackAddress + callbackPath

// Login is an operator-only terminal command. The OAuth redirect is confined
// to loopback (forwarded over SSH for a remote agent), never a chat message.
func Login(ctx context.Context, home, name string, owner int64, output io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	server, err := LoadServer(home, name)
	if err != nil {
		return err
	}
	if server.OAuth.Resource == "" {
		return errors.New("configured MCP server does not use OAuth")
	}
	return signIn(ctx, home, name, server, owner, directTransport(), func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		target, err := url.Parse(args.URL)
		if err != nil {
			return nil, failure{"authorization_url", err}
		}
		approved, err := endpoint(server.OAuth.Authorization)
		if err != nil {
			return nil, failure{"authorization_url", err}
		}
		actual := *target
		actual.RawQuery = ""
		if actual.String() != approved.String() {
			return nil, failure{"authorization_url", errors.New("unexpected MCP authorization endpoint")}
		}
		state := target.Query().Get("state")
		if state == "" {
			return nil, failure{"authorization_url", errors.New("missing authorization state")}
		}
		return receiveCallback(ctx, output, target.String(), state, server.OAuth.Issuer)
	})
}

func signIn(ctx context.Context, home, name string, server Server, owner int64, base http.RoundTripper, fetch auth.AuthorizationCodeFetcher) error {
	client := newHTTPClient(base, server, false, "")
	store := localenv.NewStoreAt(credentialPath(home, name))
	if err := store.Load(); err != nil {
		return failure{"load_credentials", err}
	}
	var token oauth2.Token
	var clientID string
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		RedirectURL: redirectURL,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				ClientName: "GoAster MCP", RedirectURIs: []string{redirectURL},
				TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"},
			},
		},
		AuthorizationCodeFetcher: fetch,
		ScopeFilter:              func(_ []string) []string { return append([]string(nil), server.OAuth.Scopes...) },
		RequestRefreshToken:      true,
		Client:                   &client,
		NewTokenSource: func(_ context.Context, config *oauth2.Config, granted *oauth2.Token) (oauth2.TokenSource, error) {
			if config.ClientID == "" || config.ClientSecret != "" || config.Endpoint.TokenURL != server.OAuth.Token ||
				!granted.Valid() || granted.Expiry.IsZero() || granted.RefreshToken == "" || granted.Type() != "Bearer" {
				return nil, errors.New("unexpected MCP token response or client configuration")
			}
			clientID, token = config.ClientID, *granted
			return oauth2.StaticTokenSource(granted), nil
		},
	})
	if err != nil {
		return failure{"oauth_setup", err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.OAuth.Resource, nil)
	if err != nil {
		return failure{"oauth_challenge", err}
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := client.Do(req)
	if err != nil {
		return failure{"oauth_challenge", err}
	}
	if res.StatusCode != http.StatusUnauthorized {
		return failure{"oauth_challenge", errors.Join(httpFailure{res.StatusCode}, res.Body.Close())}
	}
	// Let the SDK validate discovery and perform registration, PKCE, state and
	// issuer verification and the token exchange. No automatic reauthorization.
	if err := errors.Join(handler.Authorize(ctx, req, res), res.Body.Close()); err != nil {
		return failure{"oauth_authorize", err}
	}
	if clientID == "" || token.AccessToken == "" {
		return failure{"oauth_authorize", errors.New("authorization completed without credentials")}
	}
	if err := store.Save(credentialValues(server, owner, clientID, token)); err != nil {
		return failure{"save_credentials", err}
	}
	return nil
}

type callback struct {
	code, state, issuer string
	denied              bool
}

func callbackHandler(accepted chan<- callback, state, issuer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Host != callbackAddress || r.URL.Path != callbackPath || r.Method != http.MethodGet || len(r.URL.RawQuery) > 8192 {
			http.Error(w, "Invalid MCP callback.", http.StatusBadRequest)
			return
		}
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(values["state"]) != 1 || subtle.ConstantTimeCompare([]byte(values.Get("state")), []byte(state)) != 1 ||
			len(values["iss"]) != 1 || values.Get("iss") != issuer {
			http.Error(w, "Invalid MCP callback.", http.StatusBadRequest)
			return
		}
		result := callback{code: values.Get("code"), state: values.Get("state"), issuer: values.Get("iss"), denied: values.Get("error") == "access_denied"}
		if !(result.denied && len(values["error"]) == 1 && len(values["code"]) == 0) &&
			!(len(values["error"]) == 0 && len(values["code"]) == 1 && result.code != "") {
			http.Error(w, "Invalid MCP callback.", http.StatusBadRequest)
			return
		}
		select {
		case accepted <- result:
			_, _ = io.WriteString(w, "MCP response received. Return to your terminal to check the result.")
		default:
			http.Error(w, "MCP response already received.", http.StatusConflict)
		}
	}
}

func receiveCallback(ctx context.Context, output io.Writer, authorizationURL, state, issuer string) (_ *auth.AuthorizationResult, err error) {
	listener, err := net.Listen("tcp4", callbackAddress)
	if err != nil {
		return nil, failure{"callback_listen", err}
	}
	accepted := make(chan callback, 1)
	server := http.Server{Handler: callbackHandler(accepted, state, issuer), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if stopErr := server.Shutdown(closeCtx); stopErr != nil {
			err = errors.Join(err, failure{"callback_close", errors.Join(stopErr, server.Close())})
		}
	}()
	if _, err := fmt.Fprintf(output, "Open this URL in your browser. Select the intended account and approve read-only access only. Cancel if read-only is unavailable.\n%s\n", authorizationURL); err != nil {
		return nil, failure{"authorization_output", err}
	}
	select {
	case got := <-accepted:
		if got.denied {
			return nil, context.Canceled
		}
		return &auth.AuthorizationResult{Code: got.code, State: got.state, Iss: got.issuer}, nil
	case err := <-done:
		return nil, failure{"callback_listen", err}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
