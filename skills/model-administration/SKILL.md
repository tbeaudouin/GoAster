---
name: model-administration
description: Owner/operator-only workflow for configuring and testing OpenAI models, named presets, and reasoning effort.
---

# GoAster model administration

Use this skill only when the owner or operator asks to add or change a configured OpenAI model or named preset. Do not expose model administration as a public chat command.

1. Read the actual instance's `~/.goaster/artefacts/config/openai-models.json` and save the complete previous runtime JSON for restoration. Do not use a compiled template or fallback.
2. Change only the requested entry. Keep all chat selections unchanged.
   - For a model, use its exact provider `id`; set or change an alias only if requested.
   - For a separate named preset on the same model, first verify that the running GoAster version supports `preset_id` and exact preset diagnostics. If not, stop without changing the config. Resolve the original entry in the runtime JSON (for example, alias `sol`), leave it unchanged, and add an entry with the same provider `id` and the requested `preset_id` (for example, `solh`). The preset ID is selectable as-is, so it does not need an alias. It must not collide with another preset ID, any provider model ID, or another entry's alias. When updating a preset, identify it by its exact `preset_id` and keep that ID stable.
   - Set `reasoning_effort` only if requested and supported by the exact model and OpenAI backend in use. GoAster accepts `none`, `minimal`, `low`, `medium`, `high`, and `xhigh`, but not every model or backend supports every value. Leave existing effort unchanged unless asked to change or reset it. Omit the field for a new entry with no requested effort. To restore the provider default, remove `reasoning_effort`. `none` is explicit, not a reset. A preset does not inherit effort from another entry.
   - Set `persistent_reasoning: true` only for an explicitly requested `gpt-6.3-astra` named preset, without fixed `reasoning_effort`. Before changing the configuration, tell the user that interactive turns using the preset will automatically be billed through the OpenAI API, separately from any subscription. It uses the protected OpenAI API key and stored Responses. No billing suffix is required: `/m PRESET_ID` selects it. Do not select it automatically or change the instance login, other chat selections, or scheduled routing.
   - Use the existing protected atomic workflow: validate the complete JSON, write a restricted same-directory temporary file, sync it, and atomically replace the runtime file.
3. Run `goaster-agent test-model EXACT_MODEL_ID` for a model or `goaster-agent test-model EXACT_PRESET_ID` for a preset. Never test a preset with the shared provider ID or an alias; that would not verify the candidate. Run as the same service user with the same instance HOME and environment and its own agent-auth.json. Do not pass shell secrets or inherit unrelated credentials. This uses the normal provider and runtime configuration, including the candidate entry’s `reasoning_effort` if set, in a separate local process; it does not prove a live Telegram turn. Retain the change only if the diagnostic succeeds with an exact sentinel match. The old prompt and test-prompt commands cannot verify a candidate.
4. On failure, timeout, mismatch, unavailable model, or uncertainty, restore the complete previous runtime JSON using the same protected atomic workflow and report that the candidate was not retained. No restart is needed; runtime configuration is re-read.
