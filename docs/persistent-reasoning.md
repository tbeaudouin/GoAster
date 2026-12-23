# Persistent reasoning in Telegram

Ask GoAster to run a task in the background from any chat model. Persistent runs
always use `gpt-6.3-astra` through OpenAI's beta Responses background mode, with
separately billed API usage. Your regular chat model is unchanged.
GoAster uses `OPENAI_API_KEY` from its protected settings for the background
run only, even when your regular chat uses a ChatGPT subscription. Add the key
through private `/env`; you do not need to switch login mode. GoAster checks
for the key locally before proposing and rechecks on confirmation. These
checks do not validate or contact OpenAI, and do not change your chat login.

Each Telegram chat and topic can have one pending proposal or active run. Review
the task, then send `/background confirm` in the same chat and topic within ten
minutes. `/background decline` discards the proposal. GoAster does not submit
work before confirmation. No command needs a run ID. Use `/background status`
from the same account, chat, and topic to see any pending proposal, the active
run, or the latest result. While a run is active, status shows
its latest timestamped checklist (done, in progress, blocked, or next), or
“No progress update yet.” The model can replace its checklist at meaningful
checkpoints. GoAster records it when it receives the model's progress tool
call; it cannot report what's happening during uninterrupted provider
reasoning or an ongoing tool call. Progress updates count toward the run's
tool budget. When the run completes, status shows the final answer instead.
GoAster does not send an unsolicited completion message.

Use `/background stop` to request cancellation of the active run. This stops
GoAster from continuing the task and requests cancellation of a known pending
provider response. It cannot undo completed actions or guarantee that an
in-flight submission or tool action had no effect. Use `/background status`
to check the outcome. The standalone `/stop` command still cancels only the
active chat turn.

Background runs can use the same shell and environment as foreground runs.
They do not receive direct cron, migration scheduling, or nested-start tools.
Instructions against changing schedules or bypassing approvals are behavioral
guidance, not a sandbox. Keep confidential results out of shared chats.

GoAster stores job state privately and polls stored provider response IDs after
restart. It does not replay submitted requests or tool actions whose outcome
could not be recorded. OpenAI may mark a run incomplete when the reasoning
deadline is reached. Background mode stores responses on the provider; do not
use it for tasks that require stateless requests.
