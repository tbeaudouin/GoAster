package chat

import (
	"context"
	"errors"
	"net/http"

	"goaster/internal/diagnostics"
)

// finishPersistentStop runs after local work has unwound; only a polling
// checkpoint identifies a provider response that might still be running.
func finishPersistentStop(ctx context.Context, store persistentStore, job persistentJob, environment func() (map[string]string, error), transport http.RoundTripper) {
	phase := "cancelled"
	switch job.Work.Phase {
	case "submitting", "running_tool", "cancelling":
		// Don't replay an interrupted POST or claim an in-flight action was undone.
		phase = "stop_uncertain"
	case "polling":
		phase = "stop_uncertain"
		values, err := environment()
		if err == nil {
			credential := persistentAPIKey(values)
			err = validatePersistentCredential(credential)
			if err == nil {
				job.Work.Phase = "cancelling"
				if err = store.save(job, false); err == nil {
					var response persistentResponse
					response, err = cancelPersistentResponse(ctx, transport, credential, job.Work.ResponseID)
					if err == nil {
						switch response.Status {
						case "cancelled":
							phase = "cancelled"
						case "completed", "failed", "incomplete":
							phase = "stopped"
						default:
							err = errors.New("provider did not confirm a terminal response")
						}
					}
				}
			}
		}
		if err != nil && ctx.Err() == nil {
			diagnostics.Error("persistent.stop.provider", err)
		}
	}
	if ctx.Err() != nil {
		return
	}
	job.Work.Phase = phase
	if err := store.save(job, false); err != nil {
		diagnostics.Error("persistent.stop.result", err)
	}
}
