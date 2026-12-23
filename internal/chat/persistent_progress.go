package chat

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const persistentProgressTool = "update_background_progress"

const persistentProgressInstructions = "For multi-step tasks, use update_background_progress early to share a short checklist, then replace it at meaningful checkpoints. Report only work actually done, underway, blocked, or planned. Send updates before starting longer steps when practical. Skip updates for simple tasks or if the requester asks not to use tools. Use brief, user-facing descriptions only; never include private reasoning, credentials, or raw inputs or tool output."

const (
	persistentProgressMaxSteps = 6
	persistentProgressMaxLabel = 160
)

var persistentProgressToolDefinition = codexTool{
	Name:        persistentProgressTool,
	Description: "Replace this background run's user-visible checklist with the latest meaningful checkpoint. This is separate from the final answer.",
	Parameters: map[string]any{
		"type": "object", "required": []string{"steps"}, "additionalProperties": false,
		"properties": map[string]any{
			"steps": map[string]any{
				"type": "array", "minItems": 1, "maxItems": persistentProgressMaxSteps,
				"items": map[string]any{
					"type": "object", "required": []string{"label", "state"}, "additionalProperties": false,
					"properties": map[string]any{
						"label": map[string]any{"type": "string", "maxLength": persistentProgressMaxLabel, "description": "A short step label (up to 160 UTF-8 bytes)."},
						"state": map[string]any{"type": "string", "enum": []string{"done", "in_progress", "blocked", "next"}},
					},
				},
			},
		},
	},
}

type persistentProgressStep struct {
	Label string `json:"label"`
	State string `json:"state"`
}

type persistentProgress struct {
	UpdatedAt time.Time                `json:"updated_at"`
	Steps     []persistentProgressStep `json:"steps"`
}

// Validate and redact before checkpointing so the raw progress arguments never
// have to be written to disk. Invalid updates leave the last checklist intact.
func parsePersistentProgress(arguments string, redact func(string) string) []persistentProgressStep {
	if len(arguments) > 8<<10 {
		return nil
	}
	var input struct {
		Steps []persistentProgressStep `json:"steps"`
	}
	if err := json.Unmarshal([]byte(arguments), &input); err != nil || len(input.Steps) == 0 || len(input.Steps) > persistentProgressMaxSteps {
		return nil
	}
	for i, step := range input.Steps {
		if persistentProgressStateLabel(step.State) == "" {
			return nil
		}
		label := sanitizeTerminalText(step.Label)
		if redact != nil {
			label = redact(label)
		}
		label = strings.Join(strings.Fields(label), " ")
		if label == "" || len(label) > persistentProgressMaxLabel {
			return nil
		}
		input.Steps[i].Label = label
	}
	return input.Steps
}

func persistentProgressStateLabel(state string) string {
	switch state {
	case "done":
		return "Done"
	case "in_progress":
		return "In progress"
	case "blocked":
		return "Blocked"
	case "next":
		return "Next"
	default:
		return ""
	}
}

func (progress persistentProgress) runningStatus() string {
	const running = "Background run is in progress."
	if len(progress.Steps) == 0 || progress.UpdatedAt.IsZero() {
		return running + "\nNo progress update yet."
	}
	var reply strings.Builder
	fmt.Fprintf(&reply, "%s\nLast updated: %s", running, progress.UpdatedAt.UTC().Format("2006-01-02 15:04:05 UTC"))
	for _, step := range progress.Steps {
		fmt.Fprintf(&reply, "\n%s: %s", persistentProgressStateLabel(step.State), step.Label)
	}
	return reply.String()
}
