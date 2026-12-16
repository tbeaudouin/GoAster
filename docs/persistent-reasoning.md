# Persistent reasoning in Telegram

Ask GoAster to run a task in the background. The active model must be
`gpt-6.3-astra`, selected through the existing model registry. The API-key path
uses OpenAI's beta Responses background mode and bills API usage. ChatGPT
subscription support is unverified and is not enabled. GoAster does not switch
models or authentication modes for you.

Review the proposed task, then send `/background confirm ID` in the same chat
and topic within ten minutes. `/background decline ID` discards the proposal.
GoAster does not submit the task before confirmation. Use `/background status ID`
from the same account, chat, and topic to check progress or retrieve the result.
This version does not send an unsolicited completion message.

Background runs can use the same shell and environment as foreground runs.
They do not receive direct cron, migration scheduling, or nested-start tools.
Instructions against changing schedules or bypassing approvals are behavioral
guidance, not a sandbox. Keep confidential results out of shared chats.

GoAster stores job state privately and polls stored provider response IDs after
restart. It does not replay submitted requests or tool actions whose outcome
could not be recorded. OpenAI may mark a run incomplete when the reasoning
deadline is reached. Background mode stores responses on the provider; do not
use it for tasks that require stateless requests.
