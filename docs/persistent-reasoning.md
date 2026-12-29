# Synchronous persistent reasoning in Telegram

In an OpenAI chat, `/m` shows the current selection. Astra is not listed as an available preset.
Use `/m astra-pr` to select the shipped Astra preset for
all topics in that chat. Then send messages normally. The agent completes
reasoning and tool calls in the same interactive turn. Use `/stop` in its
originating topic to cancel the current turn; cancellation cannot undo a
completed tool action or guarantee a billing refund. Use `/m terra` or another
regular selection to switch back. Other chats and the instance login are unchanged.

The preset uses `OPENAI_API_KEY` from protected settings, even when the regular
OpenAI login is a subscription. If needed, add the key via the owner's private
`/env` workflow. Interactive turns on any preset configured with
`persistent_reasoning: true` are automatically billed through the OpenAI API.
GoAster sends synchronous stored Responses and carries the latest response ID
in memory only, so the provider can continue the reasoning across tool calls and consecutive successful turns in one topic.
A model change followed by a standard turn, restart, compaction, clear, or approaching
24-hour deadline starts a new chain with bounded quoted history. A rejected missing
parent can be replaced once before tools run. Tool continuations are never replayed.
Across chains only saved, sanitized evidence and replies transfer, not raw tool
payloads, hidden reasoning, or old image bytes. The provider stores
responses; this is not a stateless data path. GoAster neither polls nor resumes
a timed-out or interrupted turn. The turn is capped at 18 minutes. Unattended
scheduled turns do not inherit this paid preset; they use the ordinary default
when the chat is on Astra.

New configurations include `astra-pr`. For an existing installation, the
operator can add the following via the protected model administration workflow
without changing chat selections or the instance login:

```json
{"id":"gpt-6.3-astra","preset_id":"astra-pr","persistent_reasoning":true}
```

Use a new selector, do not repurpose an existing selection for API billing, and
omit `reasoning_effort` for the persistent preset. Verify the exact entry with
`goaster-agent test-model astra-pr` only with approval for its separate API usage.

Before upgrading from persistent background runs, let any live runs finish,
collect their results and reconcile uncertain outcomes on the old version.
The upgrade retires `/background` and the dedicated worker. Historical records
in `artefacts/runtime/persistent-reasoning` are left untouched and will not be
replayed by this version. Remove stale starter skill instructions from active
discovery while preserving user-owned copies. Ordinary background commands and
cron are not affected.
