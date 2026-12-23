package chat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

type persistentActiveRun struct {
	id     string
	cancel context.CancelFunc
}

type persistentRunRef struct {
	id      string
	created time.Time
}

const persistentCommandUsage = "Usage: /background confirm, /background decline, /background status, or /background stop."
const persistentRunNotFound = "Background run not found in this conversation."

func persistentInFlight(phase string) bool {
	switch phase {
	case "ready", "polling", "tools", "submitting", "running_tool", "cancelling":
		return true
	default:
		return false
	}
}

type persistentProposal struct {
	job     persistentJob
	expires time.Time
}

// RegisterPersistentRuns returns the transport-only command handler and starts
// recovery. Only authenticated Telegram request metadata may reach the handler.
func RegisterPersistentRuns(ctx context.Context, provider ToolRegistrar, owner func() (int64, error)) (func(context.Context, string) string, func(), error) {
	directory, err := artefacts.EnsureRuntimeDirectory("runtime", "persistent-reasoning")
	if err != nil {
		return nil, nil, err
	}
	return registerPersistentRuns(ctx, provider, owner, directory, persistentEnvironment, nil)
}

func registerPersistentRuns(ctx context.Context, provider ToolRegistrar, owner func() (int64, error), directory string, environment func() (map[string]string, error), transport http.RoundTripper) (func(context.Context, string) string, func(), error) {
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
	proposals := make(map[persistentOrigin]persistentProposal)
	active := make(map[persistentOrigin]persistentActiveRun)
	latest := make(map[persistentOrigin]persistentRunRef)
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
	checkAPIKey := func() error {
		values, err := environment()
		if err != nil {
			return fmt.Errorf("load protected authentication settings: %w", err)
		}
		return validatePersistentCredential(persistentAPIKey(values))
	}
	launch := func(job persistentJob) {
		// Called with mu held; no model traffic or tools run on the chat handler.
		origin, id := job.Origin, job.ID
		jobCtx := WithConversationThreadID(WithConversationID(WithConversationType(ctx, job.ConversationType), origin.ChatID), origin.ThreadID)
		jobCtx, cancelJob := context.WithDeadline(jobCtx, job.Work.Deadline.Add(30*time.Second))
		active[origin] = persistentActiveRun{id: id, cancel: cancelJob}
		workers.Go(func() {
			defer cancelJob()
			// Only this worker advances the run. Stop marks the durable record under
			// the same lock, so a racing checkpoint cannot erase the request.
			defer func() {
				mu.Lock()
				current, err := store.load(id)
				if err == nil && current.Work.StopRequested && persistentInFlight(current.Work.Phase) && ctx.Err() == nil {
					mu.Unlock()
					finishPersistentStop(ctx, store, current, func() (map[string]string, error) {
						if !authorized(origin) {
							return nil, errors.New("original requester no longer authorized")
						}
						return environment()
					}, transport)
					mu.Lock()
				}
				delete(active, origin)
				mu.Unlock()
			}()
			initial := job.Work.Phase
			checkpoint := func(work persistentWork) error {
				mu.Lock()
				defer mu.Unlock()
				next, err := store.load(id)
				if err != nil {
					return err
				}
				if next.Work.StopRequested {
					return context.Canceled
				}
				next.Work = work
				return store.save(next, false)
			}
			fail := func(err error, phase string) {
				mu.Lock()
				current, loadErr := store.load(id)
				mu.Unlock()
				if loadErr == nil && current.Work.StopRequested {
					return
				}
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
			if job.Work.StopRequested {
				return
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
				if err := validatePersistentCredential(credential); err != nil {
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
					redactProgress: func(label string) string {
						// Redact overlapping values together, including the exact key in use.
						redactions := maps.Clone(values)
						redactions[localenv.OpenAIKeyName] = credential.AccessToken
						return redactShellOutput(label, redactions)
					},
					request: func(requestCtx context.Context, id string, payload []byte) (persistentResponse, error) {
						return requestPersistentResponse(requestCtx, transport, credential, id, payload)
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
		if err := checkAPIKey(); err != nil {
			return persistentEligibilityReply(err), nil
		}
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if stopping || ctx.Err() != nil {
			return "Background request was cancelled.", nil
		}
		for scope, p := range proposals {
			if !now.Before(p.expires) {
				delete(proposals, scope)
			}
		}
		if _, ok := proposals[origin]; ok {
			return "This topic already has a pending background proposal. Use /background status, /background confirm, or /background decline.", nil
		}
		if _, ok := active[origin]; ok {
			return "This topic already has a background run. Use /background status or /background stop.", nil
		}
		if ref, ok := latest[origin]; ok {
			job, err := store.load(ref.id)
			if err != nil || persistentInFlight(job.Work.Phase) {
				return "The previous background run is unresolved. Use /background status.", nil
			}
		}
		if len(proposals) >= 32 {
			return "Too many pending background proposals.", nil
		}
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", fmt.Errorf("generate background job reference: %w", err)
		}
		id := hex.EncodeToString(random[:])
		proposals[origin] = persistentProposal{job: persistentJob{ID: id, Origin: origin, ConversationType: ConversationType(ctx), Task: request.Task}, expires: now.Add(10 * time.Minute)}
		return fmt.Sprintf("Proposed persistent background task (up to 24 hours; API usage is billed separately):\n%s\nModel: %s\nAuthentication: OpenAI API key for this run only; regular chat is unchanged.\nConfirm in this chat/topic: /background confirm\nDecline: /background decline", request.Task, persistentReasoningModel), nil
	}
	pending := func(origin persistentOrigin) (persistentProposal, bool) {
		p, ok := proposals[origin]
		if ok && !time.Now().Before(p.expires) {
			delete(proposals, origin)
			ok = false
		}
		return p, ok
	}
	status := func(origin persistentOrigin) string {
		mu.Lock()
		defer mu.Unlock()
		if p, ok := pending(origin); ok {
			return "Background proposal pending.\n" + p.job.Task + "\nUse /background confirm or /background decline."
		}
		ref := latest[origin]
		if run, ok := active[origin]; ok {
			ref.id = run.id
		}
		if ref.id == "" {
			return persistentRunNotFound
		}
		job, err := store.load(ref.id)
		if err != nil || job.Origin != origin {
			return persistentRunNotFound
		}
		switch job.Work.Phase {
		case "completed":
			return "Background run completed.\n" + job.Work.Result
		case "expired":
			return "Background run reached its reasoning deadline."
		case "uncertain":
			return "Background run stopped: a submission or tool outcome is uncertain and was not replayed."
		case "stopped":
			return "Background run stopped. The provider response had already ended."
		case "stop_uncertain":
			return "Background run stopped locally. Cancellation of provider work or the outcome of an in-flight action could not be confirmed."
		case "failed", "incomplete", "cancelled":
			return "Background run ended: " + job.Work.Phase + "."
		default:
			if job.Work.StopRequested {
				return "Background stop requested; cancellation is pending."
			}
			return job.Work.Progress.runningStatus()
		}
	}
	register := func(name, description, field string, handler ToolHandler) error {
		return provider.RegisterTool(Tool{Name: name, Description: description, Parameters: map[string]any{"type": "object", "properties": map[string]any{field: map[string]any{"type": "string"}}, "required": []string{field}, "additionalProperties": false}, Handler: handler})
	}
	if err := provider.RegisterTool(Tool{
		Name:        persistentReadinessTool,
		Description: "Before proposing a requested persistent background run, check whether an OpenAI API key is configured. Background runs always use the pinned Astra model, independent of chat selection. This check is local only: it does not expose credentials, call OpenAI, or propose or start a run.",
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
			if err := checkAPIKey(); err != nil {
				return persistentEligibilityReply(err), nil
			}
			return "Ready to propose: an OpenAI API key is configured and background runs use " + persistentReasoningModel + " regardless of chat model. Confirmed runs use separately billed API usage; regular chat authentication is unchanged.", nil
		},
	}); err != nil {
		stop()
		return nil, nil, err
	}
	if err := register(persistentStartTool, "After persistent_run_readiness reports ready, propose, but never start, the requested persistent background run. Present the returned proposal and exact confirmation command verbatim.", "task", propose); err != nil {
		stop()
		return nil, nil, err
	}
	if err := provider.RegisterTool(Tool{
		Name:        persistentStatusTool,
		Description: "Read the current background proposal, run checklist, or latest result in this authorized Telegram chat and topic. No run ID is needed.",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Handler: func(ctx context.Context, args string) (string, error) {
			origin := persistentRequester(ctx)
			if !authorized(origin) {
				return persistentRunNotFound, nil
			}
			var request map[string]json.RawMessage
			if json.Unmarshal([]byte(args), &request) != nil || request == nil || len(request) != 0 {
				return "Use an empty JSON object to check background status.", nil
			}
			return status(origin), nil
		},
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
	// Upgrade old state without replaying multiple runs in a topic. Prefer a
	// pending stop over another old run so a durable stop request survives.
	recoverable := make(map[persistentOrigin]persistentJob)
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
		ref := persistentRunRef{id: id, created: job.created()}
		if prior := latest[job.Origin]; prior.id == "" || !ref.created.Before(prior.created) {
			latest[job.Origin] = ref
		}
		if !persistentInFlight(job.Work.Phase) {
			continue
		}
		if other, ok := recoverable[job.Origin]; ok {
			if (!job.Work.StopRequested && other.Work.StopRequested) ||
				(job.Work.StopRequested == other.Work.StopRequested && job.created().Before(other.created())) {
				job, other = other, job
			}
			other.Work.Phase = "uncertain"
			if err := store.save(other, false); err != nil {
				mu.Unlock()
				stop()
				return nil, nil, fmt.Errorf("reconcile duplicate background run: %w", err)
			}
		}
		recoverable[job.Origin] = job
	}
	for _, job := range recoverable {
		launch(job)
	}
	mu.Unlock()
	command := func(ctx context.Context, text string) string {
		origin := persistentRequester(ctx)
		args := strings.Fields(text)
		if len(args) != 2 || args[0] != telegramcommands.BackgroundCommand {
			return persistentCommandUsage
		}
		if !authorized(origin) {
			return persistentRunNotFound
		}
		action := args[1]
		if action == "status" {
			return status(origin)
		}
		if action != "confirm" && action != "decline" && action != "stop" {
			return persistentCommandUsage
		}
		mu.Lock()
		defer mu.Unlock()
		if stopping || ctx.Err() != nil {
			return "Background request was cancelled."
		}
		if action == "stop" {
			run, ok := active[origin]
			if !ok {
				return "No running background task in this conversation. To discard a proposal, use /background decline."
			}
			job, err := store.load(run.id)
			if err == nil && !persistentInFlight(job.Work.Phase) {
				return "The background run has already ended. Use /background status."
			}
			if err == nil && job.Work.StopRequested {
				return "Background stop already requested. Use /background status."
			}
			if err == nil {
				job.Work.StopRequested = true
				err = store.save(job, false)
				// Publication can precede a directory sync error. If the stop
				// marker is visible, still wake the worker to reconcile it.
				if err != nil {
					if current, readErr := store.load(run.id); readErr == nil && current.Work.StopRequested {
						run.cancel()
					}
				}
			}
			if err != nil {
				diagnostics.Error("persistent.stop.checkpoint", err)
				return "Could not record a background stop request. Check /background status before trying again."
			}
			run.cancel()
			return "Background stop requested. Use /background status to check the outcome."
		}
		p, ok := pending(origin)
		if !ok {
			return "No pending background proposal in this conversation."
		}
		if action == "decline" {
			delete(proposals, origin)
			return "Background proposal declined."
		}
		if len(active) >= 4 {
			return "Background capacity is full. Try confirming again before the proposal expires."
		}
		if err := checkAPIKey(); err != nil {
			delete(proposals, origin)
			return persistentEligibilityReply(err) + " Request a new proposal after resolving this."
		}
		delete(proposals, origin)
		p.job.CreatedAt = time.Now().UTC()
		p.job.Work = persistentWork{Phase: "ready", Deadline: p.job.CreatedAt.Add(24 * time.Hour)}
		if err := store.save(p.job, true); err != nil {
			diagnostics.Error("persistent.confirm.checkpoint", err)
			// Publication may have succeeded before directory sync failed. Do not
			// launch or queue another job while the durable record is unresolved.
			if _, loadErr := store.load(p.job.ID); !errors.Is(loadErr, os.ErrNotExist) {
				latest[origin] = persistentRunRef{id: p.job.ID, created: p.job.CreatedAt}
			}
			return "Could not confirm durable launch. Check /background status before requesting a new run."
		}
		latest[origin] = persistentRunRef{id: p.job.ID, created: p.job.CreatedAt}
		launch(p.job)
		return "Background run started. Use /background status to check progress or retrieve the result."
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
	case errors.Is(err, errPersistentAPIKeyUnavailable):
		return "Persistent reasoning needs OPENAI_API_KEY. Add or correct it through private /env; you do not need to switch chat login modes."
	default:
		diagnostics.Error("persistent.eligibility", err)
		return "Persistent reasoning eligibility could not be verified."
	}
}
