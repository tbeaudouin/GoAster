package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goaster/internal/diagnostics"
)

func TestSkillHistoryRestartReloadAndErrors(t *testing.T) {
	setupSkillFixture(t)
	home, _ := os.UserHomeDir()
	root := filepath.Join(home, ".goaster", "artefacts", "skills")
	for i := 0; i < 11; i++ {
		name := fmt.Sprintf("skill-%02d", i)
		dir := filepath.Join(root, name)
		writeFixture(t, filepath.Join(dir, "META.md"), "name: "+name+"\ndescription: Test skill.\n")
		writeFixture(t, filepath.Join(dir, "SKILL.md"), "FULL CONTENT "+name)
		writeFixture(t, filepath.Join(dir, "AUTH.md"), "authentication")
	}
	var next, seen string
	var removeBeforeLoad string
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req codexRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		data, _ := json.Marshal(req.Input)
		seen = string(data)
		calls++
		if next != "" {
			if removeBeforeLoad != "" {
				if err := os.Remove(removeBeforeLoad); err != nil {
					t.Error(err)
				}
				removeBeforeLoad = ""
			}
			arg := next
			next = ""
			encoded, _ := json.Marshal(arg)
			fmt.Fprintf(w, `{"output":[{"type":"function_call","call_id":"load","name":"load_skill","arguments":%s}]}`, encoded)
			return
		}
		fmt.Fprint(w, `{"output_text":"done"}`)
	}))
	defer server.Close()
	creds := CredentialStore{Path: filepath.Join(t.TempDir(), "credentials")}
	if err := creds.Save(Credential{AccessToken: "test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	provider := NewCodexProvider(creds)
	provider.backendURL = server.URL
	provider.httpClient = server.Client()
	path := filepath.Join(t.TempDir(), "session.json")
	session, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 11; i++ {
		next = fmt.Sprintf(`{"name":"skill-%02d"}`, i)
		if _, err = session.Reply(context.Background(), "load"); err != nil {
			t.Fatal(err)
		}
	}
	restarted, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.Reply(context.Background(), "continue"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 11; i++ {
		if !strings.Contains(seen, fmt.Sprintf("FULL CONTENT skill-%02d", i)) {
			t.Fatalf("missing skill %d after restart", i)
		}
	}
	writeFixture(t, filepath.Join(root, "skill-00", "SKILL.md"), "CHANGED CONTENT")
	next = `{"name":"skill-00"}`
	if _, err = restarted.Reply(context.Background(), "reload"); err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.Reply(context.Background(), "continue"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen, "FULL CONTENT skill-00") || !strings.Contains(seen, "CHANGED CONTENT") {
		t.Fatal("reload did not preserve both versions")
	}
	next = `{"name":"missing"}`
	if reply, err := restarted.Reply(context.Background(), "missing skill"); err != nil || reply != "done" {
		t.Fatalf("missing skill aborted the turn: %q, %v", reply, err)
	}
	if !strings.Contains(seen, `"type":"function_call_output","call_id":"load","output":"Skill not found: missing"`) {
		t.Fatal("missing-skill result was not sent to the model")
	}
	if _, err = restarted.Reply(context.Background(), "next turn"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(seen, "Skill not found: missing") {
		t.Fatal("missing-skill result was persisted as guidance")
	}
	next = `{bad`
	if _, err = restarted.Reply(context.Background(), "bad skill"); err == nil {
		t.Fatal("expected malformed skill request to fail")
	}
	// An installed skill that loses a required file after discovery is not absent.
	removeBeforeLoad = filepath.Join(root, "skill-00", "AUTH.md")
	next = `{"name":"skill-00"}`
	if _, err = restarted.Reply(context.Background(), "broken skill"); SkillRecoveryMessage(err) != skillResetMessage {
		t.Fatalf("expected skill recovery for broken installation: %v", err)
	}
	if calls < 27 {
		t.Fatalf("unexpected requests: %d", calls)
	}
}

func TestMissingSkillDoesNotCreateActionUncertainty(t *testing.T) {
	setupSkillFixture(t)
	for _, priorAction := range []bool{false, true} {
		t.Run(fmt.Sprintf("prior action=%t", priorAction), func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if priorAction && requests == 1 {
					writeCodexFunctionCall(t, w, "action", "shell_execute", `{}`)
					return
				}
				if requests == 1 || priorAction && requests == 2 {
					writeCodexFunctionCall(t, w, "lookup", "load_skill", `{"name":"missing"}`)
					return
				}
				var req codexRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				found := false
				for _, item := range req.Input {
					if item.Type == "function_call_output" && item.CallID == "lookup" {
						found = item.Output == "Skill not found: missing"
					}
				}
				if !found {
					t.Error("continuation did not receive the missing skill result")
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer server.Close()
			provider := newShellTestProvider(t, server)
			actions := 0
			provider.tools.byName["shell_execute"] = func(context.Context, string) (string, error) {
				actions++
				return "done", nil
			}
			_, status, err := provider.requestReply(context.Background(), Credential{}, DefaultModel, nil, true)
			progress, ok := ToolProgressDetails(err)
			if err == nil || status != http.StatusUnauthorized || !ok || progress.Started != actions || progress.Completed != actions {
				t.Fatalf("status=%d progress=%+v actions=%d err=%v", status, progress, actions, err)
			}
			wantActions := 0
			if priorAction {
				wantActions = 1
			}
			if actions != wantActions || requests != 2+wantActions || (ScheduledActionReviewMessage(err) != "") != priorAction {
				t.Fatalf("requests=%d actions=%d err=%v", requests, actions, err)
			}
		})
	}
}

func TestSkillGuidanceCompactionAndLegacyMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	messages := numberedHistory(254)
	messages[2] = ChatMessage{Role: "guidance", Content: "complete workflow for compaction"}
	state := map[string]any{"version": sessionFormatVersion, "summary": "previous summary", "messages": messages, "selected_skills": []any{map[string]any{"name": "missing"}, map[string]any{}}}
	data, _ := json.Marshal(state)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	provider := &summaryTestProvider{}
	session, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Reply(context.Background(), "continue"); err != nil {
		t.Fatal(err)
	}
	summaries, _ := provider.calls()
	if len(summaries) == 0 {
		t.Fatal("compaction did not run")
	}
	found := false
	for _, m := range summaries[0].messages {
		if m.Role == "guidance" && m.Content == "complete workflow for compaction" {
			found = true
		}
	}
	if !found {
		t.Fatal("compaction omitted guidance")
	}
	restarted, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil || restarted.summary == "" {
		t.Fatalf("summary lost on restart: %v", err)
	}
}

func TestSkillFailureDiagnosticsRedactPrivateDetails(t *testing.T) {
	err := skillRecovery(errors.New("private-name /private/path secret arguments"), skillResetMessage)
	log := captureChatDiagnostics(t, func() { diagnostics.Error("chat.session.reply", err) })
	if !strings.Contains(log, `skill_stage="load"`) || !strings.Contains(log, `skill_reason="invalid_or_unavailable"`) {
		t.Fatalf("diagnostic = %q", log)
	}
	for _, private := range []string{"private-name", "/private/path", "secret", "arguments"} {
		if strings.Contains(log, private) {
			t.Fatalf("private detail in diagnostic: %q", log)
		}
	}
}

func TestManyLoadsInOneTurnAndCheckpointOrdering(t *testing.T) {
	setupSkillFixture(t)
	home, _ := os.UserHomeDir()
	writeFixture(t, filepath.Join(home, ".goaster", "artefacts", "skills", "fixture-skill", "SKILL.md"), "PRIVATE WORKFLOW TEXT"+strings.Repeat("x", 105000))
	step := 0
	path := filepath.Join(t.TempDir(), "session.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req codexRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		step++
		if step == 1 {
			calls := make([]codexOutputItem, 0, 11)
			for i := 0; i < 11; i++ {
				args, _ := json.Marshal(`{"name":"fixture-skill"}`)
				calls = append(calls, codexOutputItem{Type: "function_call", CallID: fmt.Sprint(i), Name: "load_skill", Arguments: args})
			}
			json.NewEncoder(w).Encode(codexResponse{OutputText: "thinking before load", Output: calls})
			return
		}
		data, _ := json.Marshal(req.Input)
		text := string(data)
		if !strings.Contains(text, "thinking before load") || strings.Count(text, "PRIVATE WORKFLOW TEXT") != 11 {
			t.Errorf("continuation lost assistant text or skill outputs")
		}
		if step == 2 {
			calls := make([]codexOutputItem, 0, 89)
			for i := 0; i < 89; i++ {
				args, _ := json.Marshal(`{}`)
				calls = append(calls, codexOutputItem{Type: "function_call", CallID: fmt.Sprint("pressure", i), Name: "shell_execute", Arguments: args})
			}
			json.NewEncoder(w).Encode(codexResponse{Output: calls})
			return
		}
		fmt.Fprint(w, `{"output_text":"done"}`)
	}))
	defer server.Close()
	creds := CredentialStore{Path: filepath.Join(t.TempDir(), "credentials")}
	if err := creds.Save(Credential{AccessToken: "test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	provider := NewCodexProvider(creds)
	provider.backendURL = server.URL
	provider.httpClient = server.Client()
	actions := 0
	provider.tools.byName["shell_execute"] = func(context.Context, string) (string, error) {
		actions++
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		var state struct {
			Messages []ChatMessage `json:"messages"`
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return "", err
		}
		if actions == 80 && len(state.Messages) >= 1+33+2*80-1 {
			return "", fmt.Errorf("expected token pressure before slot limit: %d messages", len(state.Messages))
		}
		count := 0
		for _, message := range state.Messages {
			if message.Role == "guidance" && strings.Contains(message.Content, "PRIVATE WORKFLOW TEXT") {
				count++
			}
		}
		if count != 11 {
			return "", fmt.Errorf("durable guidance count = %d", count)
		}
		return "checked", nil
	}
	session, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Reply(context.Background(), "current user request"); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	if actions != 89 {
		t.Fatalf("actions = %d", actions)
	}
	count := 0
	for _, message := range restarted.history {
		if message.Role == "guidance" && strings.Contains(message.Content, "PRIVATE WORKFLOW TEXT") {
			count++
		}
	}
	if count != 11 {
		t.Fatalf("restart guidance count = %d", count)
	}
}

func TestManyLoadsCheckpointSlotPressure(t *testing.T) {
	setupSkillFixture(t)
	step := 0
	path := filepath.Join(t.TempDir(), "session.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req codexRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		step++
		if step == 1 {
			calls := make([]codexOutputItem, 0, 11)
			for i := 0; i < 11; i++ {
				args, _ := json.Marshal(`{"name":"fixture-skill"}`)
				calls = append(calls, codexOutputItem{Type: "function_call", CallID: fmt.Sprint(i), Name: "load_skill", Arguments: args})
			}
			json.NewEncoder(w).Encode(codexResponse{OutputText: "thinking before load", Output: calls})
			return
		}
		data, _ := json.Marshal(req.Input)
		text := string(data)
		if !strings.Contains(text, "thinking before load") || strings.Count(text, "PRIVATE WORKFLOW TEXT") != 11 {
			t.Errorf("continuation lost assistant text or skill outputs")
		}
		if step == 2 {
			calls := make([]codexOutputItem, 0, 89)
			for i := 0; i < 89; i++ {
				args, _ := json.Marshal(`{}`)
				calls = append(calls, codexOutputItem{Type: "function_call", CallID: fmt.Sprint("pressure", i), Name: "shell_execute", Arguments: args})
			}
			json.NewEncoder(w).Encode(codexResponse{Output: calls})
			return
		}
		fmt.Fprint(w, `{"output_text":"done"}`)
	}))
	defer server.Close()
	creds := CredentialStore{Path: filepath.Join(t.TempDir(), "credentials")}
	if err := creds.Save(Credential{AccessToken: "test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	provider := NewCodexProvider(creds)
	provider.backendURL = server.URL
	provider.httpClient = server.Client()
	actions := 0
	provider.tools.byName["shell_execute"] = func(context.Context, string) (string, error) {
		actions++
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		var state struct {
			Messages []ChatMessage `json:"messages"`
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return "", err
		}
		count := 0
		for _, message := range state.Messages {
			if message.Role == "guidance" && strings.Contains(message.Content, "PRIVATE WORKFLOW TEXT") {
				count++
			}
		}
		if count != 11 {
			return "", fmt.Errorf("durable guidance count = %d", count)
		}
		return "checked", nil
	}
	session, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	session.history = numberedHistory(100)
	if _, err = session.Reply(context.Background(), "current user request"); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, path)
	if err != nil {
		t.Fatal(err)
	}
	if actions != 89 {
		t.Fatalf("actions = %d", actions)
	}
	count := 0
	for _, message := range restarted.history {
		if message.Role == "guidance" && strings.Contains(message.Content, "PRIVATE WORKFLOW TEXT") {
			count++
		}
	}
	if count != 11 {
		t.Fatalf("restart guidance count = %d", count)
	}
	if len(restarted.history) >= 100+3*11+2*89 || !strings.Contains(fmt.Sprint(restarted.history), "current user request") {
		t.Fatal("checkpoint did not trim older messages while preserving the request")
	}
}

func TestWebCallsAfterSuppressedSkillBatch(t *testing.T) {
	setupSkillFixture(t)
	step, searches, fetches := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		calls := []codexOutputItem{}
		add := func(id, name, args string) {
			encoded, _ := json.Marshal(args)
			calls = append(calls, codexOutputItem{Type: "function_call", CallID: id, Name: name, Arguments: encoded})
		}
		if step == 4 {
			fmt.Fprint(w, `{"output_text":"done"}`)
			return
		}
		if step == 1 {
			add("load", "load_skill", `{"name":"fixture-skill"}`)
		}
		n, m := 4, 6
		if step == 1 {
			n, m = 4, 6
		}
		if step == 3 {
			n, m = 1, 1
		}
		for i := 0; i < n; i++ {
			add(fmt.Sprintf("s%d-%d", step, i), "web_search", `{}`)
		}
		for i := 0; i < m; i++ {
			add(fmt.Sprintf("f%d-%d", step, i), "web_fetch", `{}`)
		}
		json.NewEncoder(w).Encode(codexResponse{Output: calls})
	}))
	defer server.Close()
	creds := CredentialStore{Path: filepath.Join(t.TempDir(), "credentials")}
	if err := creds.Save(Credential{AccessToken: "test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	provider := NewCodexProvider(creds)
	provider.backendURL = server.URL
	provider.httpClient = server.Client()
	provider.tools.byName["web_search"] = func(context.Context, string) (string, error) { searches++; return "search", nil }
	provider.tools.byName["web_fetch"] = func(context.Context, string) (string, error) { fetches++; return "fetch", nil }
	_, err := provider.Reply(context.Background(), DefaultModel, "search")
	if err != nil || searches != 5 || fetches != 7 || step != 4 {
		t.Fatalf("err=%v searches=%d fetches=%d requests=%d", err, searches, fetches, step)
	}
}

func TestSkillCheckpointSaveFailureStopsContinuation(t *testing.T) {
	setupSkillFixture(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		writeCodexFunctionCall(t, w, "load", "load_skill", `{"name":"fixture-skill"}`)
	}))
	defer server.Close()
	creds := CredentialStore{Path: filepath.Join(t.TempDir(), "credentials")}
	if err := creds.Save(Credential{AccessToken: "test", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	provider := NewCodexProvider(creds)
	provider.backendURL = server.URL
	provider.httpClient = server.Client()
	session, err := NewPersistentSessionAt(Config{Model: DefaultModel}, provider, filepath.Join(t.TempDir(), "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("private checkpoint failure")
	saves := 0
	session.store.syncDirectory = func(string) error {
		saves++
		if saves == 4 {
			return cause
		}
		return nil
	}
	log := captureChatDiagnostics(t, func() { _, err = session.Reply(context.Background(), "private prompt") })
	if !errors.Is(err, cause) || !errors.Is(err, errFatalRequest) || requests != 1 {
		t.Fatalf("failure=%v requests=%d", err, requests)
	}
	if !strings.Contains(log, "ERROR") || strings.Contains(log, "private checkpoint failure") || strings.Contains(log, "private prompt") || strings.Contains(log, "PRIVATE WORKFLOW TEXT") {
		t.Fatalf("unsafe or missing diagnostic: %q", log)
	}
}
