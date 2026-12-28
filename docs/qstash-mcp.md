# Read-only QStash schedules

GoAster calls only `qstash_list_schedules` at Upstash's official hosted MCP endpoint, with `features=qstash`. The tool is available in the paired owner's private Telegram chat and to genuine scheduled turns from that chat. Choose `eu` or `us`. Results show the count and up to 100 schedule IDs, cron expressions, and pause states; destinations, headers and bodies are deliberately omitted. The integration does not publish messages or create, modify, pause, or delete schedules.

## Connect

On the agent server, run `goaster-agent qstash-login` from a private operator terminal as the same OS user as the agent service. If the browser is on a different machine, connect to the server from that machine with the SSH port forward `-L 127.0.0.1:36783:127.0.0.1:36783`. Do not expose the callback port publicly. Open the link in your browser, select the intended Upstash account, and approve **read-only** access. Cancel if the read-only option is unavailable. Do not copy the sign-in link, callback URL, or credentials into chat. When the terminal confirms sign-in, ask GoAster in the paired private chat to list schedules for the intended region. No restart is needed after sign-in.

The OAuth grant is stored separately from `/env` in the agent user's private settings and is bound to the paired owner. Revoke the grant from Upstash Console → Account → OAuth Clients. Run the same command to sign in again if required. The server-side tool allowlist is read-only regardless of the account selected, but the provider's read-only consent option is still required to limit the scope of the grant itself.
