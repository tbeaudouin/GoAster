package chat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"goaster/internal/artefacts"
	"goaster/internal/diagnostics"
	"goaster/internal/localenv"
	"goaster/internal/telegramcommands"
)

const persistentReadinessTool = "persistent_run_readiness"
const persistentStartTool = "persistent_run_start"
const persistentStatusTool = "persistent_run_status"

func IsPersistentCommand(text string) bool {
	fields := strings.Fields(text)
	return len(fields) > 0 && fields[0] == telegramcommands.BackgroundCommand
}

type persistentOriginKey struct{}

func WithPersistentRequester(ctx context.Context, userID int64) context.Context {
	return context.WithValue(ctx, persistentOriginKey{}, userID)
}

func persistentRequester(ctx context.Context) persistentOrigin {
	userID, _ := ctx.Value(persistentOriginKey{}).(int64)
	chatID, _ := ConversationID(ctx)
	threadID, _ := ConversationThreadID(ctx)
	return persistentOrigin{UserID: userID, ChatID: chatID, ThreadID: threadID}
}

type persistentProposal struct {
	job     persistentJob
	expires time.Time
}

// RegisterPersistentRuns returns the transport-only command handler and starts
// recovery. Only authenticated Telegram request metadata may reach the handler.
func RegisterPersistentRuns(ctx context.Context, provider ToolRegistrar, registry ModelRegistry, owner func() (int64, error)) (func(context.Context, string) string, func(), error) {
	directory, err := artefacts.EnsureRuntimeDirectory("runtime", "persistent-reasoning")
	if err != nil {
		return nil, nil, err
	}
	return registerPersistentRuns(ctx, provider, registry.Current, owner, directory, persistentEnvironment, nil)
}

func registerPersistentRuns(ctx context.Context, provider ToolRegistrar, current func(int64) (ModelState, error), owner func() (int64, error), directory string, environment func() (map[string]string, error), transport http.RoundTripper) (func(context.Context, string) string, func(), error) {
	registrar, ok := provider.(interface {
		persistentTools(context.Context) []codexTool
		persistentHandler(string, context.Context) (ToolHandler, bool)
	})
	if !ok {
		return nil, nil, errors.New("persistent reasoning tool registry unavailable")
	}
	ctx, cancel := context.WithCancel(ctx)
	store := persistentStore{directory: directory}
	var mu sync.Mutex
	var workers sync.WaitGroup
	var stopping bool
	proposals := make(map[string]persistentProposal)
	active := make(map[string]bool)
	authorized := func(origin persistentOrigin) bool {
		if !origin.valid() {
			return false
		}
		id, err := owner()
		if err != nil {
			diagnostics.Error("persistent.owner", err)
			return false
		}
		return id == origin.UserID
	}
	selection := func(chatID int64) error {
		state, err := current(chatID)
		if err != nil {
			return fmt.Errorf("check selected model: %w", err)
		}
		if state.Selection.ID != persistentReasoningModel {
			return errPersistentModelRequired
		}
		values, err := environment()
		if err != nil {
			return fmt.Errorf("load protected authentication settings: %w", err)
		}
		return persistentEligibility(state.Selection.ID, persistentAPIKey(values))
	}
	launch := func(job persistentJob) {
		// Called with mu held; no model traffic or tools run on the chat handler.
		active[job.ID] = true
		workers.Go(func() {
			defer func() { mu.Lock(); delete(active, job.ID); mu.Unlock() }()
			initial := job.Work.Phase
			jobCtx := WithConversationThreadID(WithConversationID(WithConversationType(ctx, job.ConversationType), job.Origin.ChatID), job.Origin.ThreadID)
			jobCtx, cancelJob := context.WithDeadline(jobCtx, job.Work.Deadline.Add(30*time.Second))
			defer cancelJob()
			checkpoint := func(work persistentWork) error { next := job; next.Work = work; return store.save(next, false) }
			fail := func(err error, phase string) {
				diagnostics.Error("persistent.worker", err, diagnostics.Field{Key: "phase", Value: phase}, diagnostics.Field{Key: "model", Value: persistentReasoningModel})
				// On shutdown, retain the last durable marker for startup reconciliation.
				if ctx.Err() != nil {
					return
				}
				next := job.Work
				switch phase {
				case "submitting", "running_tool":
					next.Phase = "uncertain"
				default:
					next.Phase = "failed"
				}
				if jobCtx.Err() != nil && next.Phase == "failed" {
					next.Phase = "expired"
				}
				if err := checkpoint(next); err != nil {
					diagnostics.Error("persistent.failure_checkpoint", err)
				}
			}
			if !authorized(job.Origin) {
				fail(errors.New("original requester no longer authorized"), initial)
				return
			}
			for {
				if ctx.Err() != nil {
					return
				}
				switch job.Work.Phase {
				case "completed", "failed", "incomplete", "expired", "cancelled", "uncertain":
					return
				}
				if job.Work.Phase == "submitting" || job.Work.Phase == "running_tool" {
					worker := persistentWorker{checkpoint: checkpoint}
					if _, err := worker.advance(jobCtx, job.Work, job.Task); err != nil {
						diagnostics.Error("persistent.reconcile", err)
					}
					return
				}
				if err := jobCtx.Err(); err != nil {
					fail(err, job.Work.Phase)
					return
				}
				if job.Work.Phase == "ready" {
					if err := selection(job.Origin.ChatID); err != nil {
						fail(err, job.Work.Phase)
						return
					}
				}
				if !authorized(job.Origin) {
					fail(errors.New("original requester no longer authorized"), job.Work.Phase)
					return
				}
				values, err := environment()
				if err != nil {
					fail(err, job.Work.Phase)
					return
				}
				credential := persistentAPIKey(values)
				if err := persistentEligibility(persistentReasoningModel, credential); err != nil {
					fail(err, job.Work.Phase)
					return
				}
				callCtx := WithShellEnvironment(jobCtx, values)
				limit, err := effectiveToolCallLimit(callCtx)
				if err != nil {
					fail(err, job.Work.Phase)
					return
				}
				instructions, err := toolInstructionsForLimit(callCtx, limit)
				if err != nil {
					fail(err, job.Work.Phase)
					return
				}
				worker := persistentWorker{checkpoint: checkpoint, handler: registrar.persistentHandler, tools: registrar.persistentTools(callCtx), instructions: instructions, limit: limit, now: time.Now,
					request: func(requestCtx context.Context, id string, payload []byte) (persistentResponse, error) {
						return requestPersistentResponse(requestCtx, transport, credential, persistentReasoningModel, id, payload)
					}}
				next, err := worker.advance(callCtx, job.Work, job.Task)
				job.Work = next
				if err != nil {
					fail(err, next.Phase)
					return
				}
				if next.Phase == "polling" {
					if err := sleepContext(jobCtx, 10*time.Second); err != nil {
						if ctx.Err() == nil {
							fail(err, next.Phase)
						}
						return
					}
				}
			}
		})
	}
	stop := func() { cancel(); mu.Lock(); stopping = true; mu.Unlock(); workers.Wait() }
	propose := func(ctx context.Context, args string) (string, error) {
		origin := persistentRequester(ctx)
		if !authorized(origin) {
			return "A paired Telegram requester is required to propose a background run.", nil
		}
		var request struct {
			Task string `json:"task"`
		}
		if err := json.Unmarshal([]byte(args), &request); err != nil {
			return "Provide a task as JSON text.", nil
		}
		request.Task = strings.TrimSpace(request.Task)
		if request.Task == "" || len(request.Task) > 2400 {
			return "Provide a task between 1 and 2,400 bytes.", nil
		}
		if err := selection(origin.ChatID); err != nil {
			return persistentEligibilityReply(err), nil
		}
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		for id, p := range proposals {
			if !now.Before(p.expires) || p.job.Origin == origin {
				delete(proposals, id)
			}
		}
		if len(proposals) >= 32 {
			return "Too many pending background proposals.", nil
		}
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", fmt.Errorf("generate confirmation reference: %w", err)
		}
		id := hex.EncodeToString(random[:])
		proposals[id] = persistentProposal{job: persistentJob{ID: id, Origin: origin, ConversationType: ConversationType(ctx), Task: request.Task}, expires: now.Add(10 * time.Minute)}
		return fmt.Sprintf("Proposed persistent background task (up to 24 hours; API usage is billed separately):\n%s\nModel: %s\nAuthentication: OpenAI API key for this run only; regular chat is unchanged.\nConfirm in this chat/topic: /background confirm %s\nDecline: /background decline %s", request.Task, persistentReasoningModel, id, id), nil
	}
	status := func(origin persistentOrigin, id string) string {
		if !persistentJobID.MatchString(id) || !authorized(origin) {
			return "Background run not found in this conversation."
		}
		job, err := store.load(id)
		if err != nil || job.Origin != origin {
			return "Background run not found in this conversation."
		}
		switch job.Work.Phase {
		case "completed":
			return "Background run completed.\n" + job.Work.Result
		case "expired":
			return "Background run reached its reasoning deadline."
		case "uncertain":
			return "Background run stopped: a submission or tool outcome is uncertain and was not replayed."
		case "failed", "incomplete", "cancelled":
			return "Background run ended: " + job.Work.Phase + "."
		default:
			return "Background run is in progress."
		}
	}
	register := func(name, description, field string, handler ToolHandler) error {
		return provider.RegisterTool(Tool{Name: name, Description: description, Parameters: map[string]any{"type": "object", "properties": map[string]any{field: map[string]any{"type": "string"}}, "required": []string{field}, "additionalProperties": false}, Handler: handler})
	}
	if err := provider.RegisterTool(Tool{
		Name:        persistentReadinessTool,
		Description: "Before proposing a requested persistent background run, check the selected Astra model and whether an OpenAI API key is configured. This check is local only: it does not expose credentials, call OpenAI, or propose or start a run.",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Handler: func(ctx context.Context, args string) (string, error) {
			origin := persistentRequester(ctx)
			if !authorized(origin) {
				return "A paired Telegram requester is required to check background readiness.", nil
			}
			var request map[string]json.RawMessage
			if json.Unmarshal([]byte(args), &request) != nil || request == nil || len(request) != 0 {
				return "Use an empty JSON object to check background readiness.", nil
			}
			if err := selection(origin.ChatID); err != nil {
				return persistentEligibilityReply(err), nil
			}
			return "Ready to propose: Astra is selected and an OpenAI API key is configured. Confirmed runs use separately billed API usage; regular chat authentication is unchanged.", nil
		},
	}); err != nil {
		stop()
		return nil, nil, err
	}
	if err := register(persistentStartTool, "After persistent_run_readiness reports ready, propose, but never start, the requested persistent background run. Present the returned proposal and exact confirmation command verbatim.", "task", propose); err != nil {
		stop()
		return nil, nil, err
	}
	if err := register(persistentStatusTool, "Read the status or result of a persistent run from the same authorized Telegram conversation.", "id", func(ctx context.Context, args string) (string, error) {
		var request struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(args), &request) != nil {
			return "Provide a valid background run ID.", nil
		}
		return status(persistentRequester(ctx), request.ID), nil
	}); err != nil {
		stop()
		return nil, nil, err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		stop()
		return nil, nil, err
	}
	mu.Lock()
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if id == entry.Name() || !persistentJobID.MatchString(id) {
			continue
		}
		job, err := store.load(id)
		if err != nil {
			diagnostics.Error("persistent.recovery", err)
			continue
		}
		switch job.Work.Phase {
		case "ready", "polling", "tools", "submitting", "running_tool":
			launch(job)
		}
	}
	mu.Unlock()
	command := func(ctx context.Context, text string) string {
		origin := persistentRequester(ctx)
		args := strings.Fields(text)
		if len(args) != 3 || args[0] != telegramcommands.BackgroundCommand || !persistentJobID.MatchString(args[2]) {
			return "Usage: /background confirm ID, /background decline ID, or /background status ID."
		}
		if !authorized(origin) {
			return "Background run not found in this conversation."
		}
		action, id := args[1], args[2]
		if action == "status" {
			return status(origin, id)
		}
		if action != "confirm" && action != "decline" {
			return "Unknown background action."
		}
		mu.Lock()
		defer mu.Unlock()
		if stopping || ctx.Err() != nil {
			return "Background request was cancelled."
		}
		p, ok := proposals[id]
		if !ok || p.job.Origin != origin || !time.Now().Before(p.expires) {
			return "No matching, unexpired background proposal in this conversation."
		}
		delete(proposals, id)
		if action == "decline" {
			return "Background proposal declined."
		}
		if len(active) >= 4 {
			return "Background capacity is full. Request a new proposal later."
		}
		if err := selection(origin.ChatID); err != nil {
			return persistentEligibilityReply(err) + " Request a new proposal after resolving this."
		}
		p.job.Work = persistentWork{Phase: "ready", Deadline: time.Now().Add(24 * time.Hour)}
		if err := store.save(p.job, true); err != nil {
			diagnostics.Error("persistent.confirm.checkpoint", err)
			return "Could not confirm durable launch. Check status before requesting a new run: /background status " + id
		}
		launch(p.job)
		return "Background run started. Check status or retrieve the result: /background status " + id
	}
	return command, stop, nil
}

func (p *CodexProvider) persistentTools(ctx context.Context) []codexTool {
	return p.tools.definitionsFor(ctx)
}
func (p *CodexProvider) persistentHandler(name string, ctx context.Context) (ToolHandler, bool) {
	return p.tools.handlerFor(name, ctx)
}

func persistentEnvironment() (map[string]string, error) {
	store, err := localenv.NewStore()
	if err != nil {
		return nil, err
	}
	if err := store.Load(); err != nil {
		return nil, err
	}
	return store.Values(), nil
}

func persistentAPIKey(values map[string]string) Credential {
	// Persistent requests always use the Responses API. Leave the saved chat
	// mode and subscription credentials untouched.
	key := strings.TrimSpace(values[localenv.OpenAIKeyName])
	for _, ch := range key {
		if ch < '!' || ch > '~' {
			key = ""
			break
		}
	}
	return Credential{apiKeyMode: true, AccessToken: key}
}

func persistentEligibilityReply(err error) string {
	switch {
	case errors.Is(err, errPersistentModelRequired):
		return "Persistent reasoning requires Astra (" + persistentReasoningModel + "). Select it first."
	case errors.Is(err, errPersistentAPIKeyUnavailable):
		return "Persistent reasoning needs OPENAI_API_KEY. Add or correct it through private /env; you do not need to switch chat login modes."
	default:
		diagnostics.Error("persistent.eligibility", err)
		return "Persistent reasoning eligibility could not be verified."
	}
}
