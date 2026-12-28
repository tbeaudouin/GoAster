# Authentication

Only the paired owner may use this integration, in their private Telegram chat or a genuine scheduled turn from that chat.

For first use or expired consent, the operator runs `goaster-agent mcp-login upstash-qstash` in a private terminal on the agent host as the service OS user. If using a browser on another machine, forward `127.0.0.1:36783` over SSH with `-L 127.0.0.1:36783:127.0.0.1:36783`. Never expose the callback publicly. The owner picks the intended account and consents to read-only access in the browser. Cancel if read-only consent is unavailable. Never send sign-in URLs, callback URLs, codes, or tokens in chat. GoAster stores the owner-bound grant privately and does not include it in `/env` exports. No restart is required after sign-in.
