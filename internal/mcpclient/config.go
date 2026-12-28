// Package mcpclient connects to explicitly provisioned remote MCP servers.
package mcpclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"goaster/internal/protectedfile"
	"goaster/internal/publicnet"
)

const configLimit = 64 << 10
const ArgumentLimit = 16 << 10
const maxResponse = 1 << 20

var aliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
var toolPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var scopePattern = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,128}$`)
var fieldPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)

var ErrNotConfigured = errors.New("MCP server or tool is not configured")
var ErrInvalidArguments = errors.New("MCP arguments do not match the configured input schema")

type Server struct {
	Endpoint string          `json:"endpoint"`
	OAuth    OAuth           `json:"oauth,omitempty"`
	Tools    map[string]Tool `json:"tools"`
}

type OAuth struct {
	Resource         string   `json:"resource"`
	ResourceMetadata string   `json:"resource_metadata"`
	Issuer           string   `json:"issuer"`
	IssuerMetadata   string   `json:"issuer_metadata"`
	Registration     string   `json:"registration"`
	Authorization    string   `json:"authorization"`
	Token            string   `json:"token"`
	Scopes           []string `json:"scopes"`
}

type Tool struct {
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"input_schema"`
	Output Output          `json:"output"`
}

// A projection is required: no raw third-party result reaches the model.
// Arrays may arrive directly or as a named property of a response object.
type Output struct {
	Mode     string           `json:"mode"`
	ArrayKey string           `json:"array_key,omitempty"`
	Fields   map[string]Field `json:"fields"`
}

type Field struct {
	Type    string `json:"type"`
	Pattern string `json:"pattern,omitempty"`
}

func LoadServer(home, name string) (Server, error) {
	if !aliasPattern.MatchString(name) {
		return Server{}, ErrNotConfigured
	}
	base := filepath.Join(home, ".goaster")
	info, err := os.Lstat(base)
	if errors.Is(err, os.ErrNotExist) {
		return Server{}, ErrNotConfigured
	}
	if err != nil {
		return Server{}, failure{"load_config", err}
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return Server{}, failure{"load_config", errors.New("MCP settings directory is not private")}
	}
	path := filepath.Join(base, "mcp.json")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return Server{}, ErrNotConfigured
	} else if err != nil {
		return Server{}, failure{"load_config", err}
	}
	content, err := protectedfile.Read(path, configLimit)
	if err != nil {
		return Server{}, failure{"load_config", err}
	}
	var config struct {
		Servers map[string]Server `json:"servers"`
	}
	decoder := json.NewDecoder(bytes.NewReader(content.Data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return Server{}, failure{"decode_config", err}
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return Server{}, failure{"decode_config", errors.Join(errors.New("unexpected trailing MCP configuration"), err)}
	}
	server, ok := config.Servers[name]
	if !ok {
		return Server{}, ErrNotConfigured
	}
	if err := server.validate(); err != nil {
		return Server{}, failure{"decode_config", err}
	}
	return server, nil
}

func endpoint(raw string) (url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return url.URL{}, err
	}
	if len(raw) > 2048 || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.Fragment != "" || strings.Contains(raw, "#") || u.Opaque != "" || u.String() != raw || u.Port() != "" && u.Port() != "443" {
		return url.URL{}, errors.New("MCP requires exact public HTTPS endpoint URLs without credentials or fragments")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !strings.Contains(host, ".") && !strings.Contains(host, ":") || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return url.URL{}, errors.New("MCP endpoint host is not public")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !publicnet.IsPublic(ip) {
		return url.URL{}, errors.New("MCP endpoint IP is not public")
	}
	return *u, nil
}

func (s Server) validate() error {
	target, err := endpoint(s.Endpoint)
	if err != nil {
		return err
	}
	o := s.OAuth
	if o.Resource != "" {
		r, err := endpoint(o.Resource)
		if err != nil {
			return err
		}
		if target.Host != r.Host {
			return errors.New("MCP resource and tool target must share an origin")
		}
		m, err := endpoint(o.ResourceMetadata)
		if err != nil {
			return err
		}
		if m.Host != r.Host {
			return errors.New("MCP protected-resource metadata must share the resource origin")
		}
		i, err := endpoint(o.Issuer)
		if err != nil {
			return err
		}
		for _, value := range []string{o.IssuerMetadata, o.Registration, o.Authorization, o.Token} {
			u, err := endpoint(value)
			if err != nil {
				return err
			}
			if u.Host != i.Host || u.RawQuery != "" || u.ForceQuery {
				return errors.New("MCP OAuth endpoints must share the issuer origin and have no query")
			}
		}
		for _, scope := range o.Scopes {
			if !scopePattern.MatchString(scope) {
				return errors.New("invalid MCP OAuth scope")
			}
		}
	} else if o.Issuer != "" || o.ResourceMetadata != "" || o.IssuerMetadata != "" || o.Authorization != "" || o.Registration != "" || o.Token != "" || len(o.Scopes) != 0 {
		return errors.New("partial MCP OAuth configuration")
	}
	if len(s.Tools) == 0 || len(s.Tools) > 32 {
		return errors.New("invalid MCP tool allowlist size")
	}
	for alias, t := range s.Tools {
		if !aliasPattern.MatchString(alias) || !toolPattern.MatchString(t.Name) {
			return errors.New("invalid MCP tool name")
		}
		if _, err := t.validateInput(nil); err != nil {
			return err
		}
		if err := t.Output.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (t Tool) validateInput(input json.RawMessage) (map[string]any, error) {
	if len(t.Input) == 0 || len(t.Input) > ArgumentLimit {
		return nil, errors.New("invalid MCP input schema size")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(t.Input, &schema); err != nil {
		return nil, err
	}
	if schema.Type != "object" {
		return nil, errors.New("MCP input schema must describe an object")
	}
	resolved, err := schema.Resolve(nil) // No external schema loader.
	if err != nil {
		return nil, err
	}
	if input == nil {
		return nil, nil
	}
	var args map[string]any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if len(input) > ArgumentLimit || decoder.Decode(&args) != nil || args == nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, ErrInvalidArguments
	}
	if err := resolved.Validate(args); err != nil {
		return nil, errors.Join(ErrInvalidArguments, err)
	}
	return args, nil
}

func (s Server) credentialBinding() string {
	// Pin credentials to the OAuth profile and exact authenticated tool endpoint.
	// Tool projections/allowlist can be edited without rotating a grant.
	data, _ := json.Marshal(struct {
		Endpoint string
		OAuth    OAuth
	}{s.Endpoint, s.OAuth})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func credentialPath(home, name string) string {
	return filepath.Join(home, ".goaster", "mcp-oauth-"+name)
}
