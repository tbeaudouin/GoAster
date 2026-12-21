# 🚀 Quickstart

[Set up your agent on the GoAster website](https://goaster.fly.dev) in **about 5 minutes**.

> GoAster is completely free. You only pay for your Hetzner server and OpenAI access. Use an eligible ChatGPT subscription or an OpenAI API key with separately billed API usage.

## ✨ Meet GoAster

Inspired by OpenClaw and PicoClaw. Like a minimal, open-source Codex or Claude Code, running on your own server and yours to extend.

The shared core stays minimal. Your fork becomes whatever you need.

## Why GoAster?

- **Quick to start:** Follow a quick, guided setup on a small, affordable server.
- **Own your AI:** Keep your agent's skills, projects, and work knowledge on a server you control.
- **Make it your own:** Let the agent change its source code and create skills for useful automation.
- **Grow together:** Discover community skills and features, then share improvements with other builders.

## 🎬 See it in action

- [Introduction](https://www.youtube.com/watch?v=GMn6PRiqOA8)
- [Why GoAster](https://www.youtube.com/watch?v=uPSd3cpE2zk)

For the longer version, read the [GoAster manifesto](https://goaster.fly.dev/manifesto).

Start small, keep your bearings, and let your agent grow alongside the work that matters to your team. Bring a small task, a curious mind, and perhaps a helmet. ★

### OpenAI reasoning effort

In `~/.goaster/artefacts/config/openai-models.json`, add `"reasoning_effort": "high"`
to the model entry you want to configure. GoAster sends it as `reasoning.effort`
for that model in both OpenAI API-key and ChatGPT subscription modes. Supported
values depend on the model and backend; GoAster accepts `none`, `minimal`, `low`,
`medium`, `high`, and `xhigh`. Omit the field to keep the provider default.

To give an existing model a second selectable reasoning setting, leave its
entry unchanged and add another entry to the same `models` array:

```json
{"id": "gpt-6.1-sol", "preset_id": "solh", "reasoning_effort": "high"}
```

`/m solh` selects the high-reasoning preset; `/m sol` still selects the original.
Each `preset_id` must be unique and must not match a provider model ID or another
entry's alias. GoAster saves the preset ID for the chat and sends only the `id`
to OpenAI. Existing saved model IDs keep working. `goaster-agent test-model solh`
tests the preset by its exact ID without changing a chat's selection.

### Claude API key

For an existing paired instance, save `ANTHROPIC_API_KEY` through private `/env`, then send `/login claudeapikey` in the same private chat. Login checks for a saved key; the first model request verifies access and may incur Anthropic API usage charges. A Claude subscription does not provide API access. `/model` lists the active provider's configured models. Claude selections are stored separately and Sonnet is the default.

Provider switches keep locally stored conversation history. Subsequent turns send that context to the chosen provider. GoAster does not fetch prior provider data or replay tools. `/login openaisubscription` and `/login openaiapikey` switch back without transferring provider credentials. Protect keys and rotate or revoke them in the provider console if needed.
