# Calling configured HTTP APIs

The optional `http_request` tool is absent until an operator grants
access. It uses the shared interactive toolbox in host and sandbox mode.
The service makes the request on the host. Scheduled work, Companion and
Learning Share cannot use this tool. Its rules apply only to this tool.
Review the permissions of shell, web and MCP tools separately.

## Grant one route

Edit the TOML file directly and restart the bot. For example, replace
the placeholder domain and IDs below with an API and a Telegram account
you control.

```toml
[http_api.reports]
url = "https://api.example.com/v1/reports"
chat_id = 123456789
user_id = 123456789
topic_id = 0
methods = ["GET", "POST"]
query_keys = ["day"]
bearer_env = "Q_AGENT_HTTP_REPORTS_TOKEN"
```

The normal Telegram allowlist still applies. For private chats use the
same chat and user ID. In a group use its negative chat ID, a specific
requester and the exact topic ID (zero for an unthreaded chat). Others
in the group can see the preview and replies. Use a private chat for
confidential work.

Up to 16 entries are allowed. Names start with a lowercase letter and
use up to 32 lowercase letters, digits or underscores. Each URL must
specify a lowercase public DNS name and an exact path starting with a
slash. Omit ports, user information, query strings and fragments.
Choose narrow routes. Avoid general proxies, method overrides or APIs
that accept arbitrary network destinations. Only grant GET and HEAD
for strictly read-only operations.

Omit `bearer_env` for public APIs. For authentication supply a dedicated
least-privilege token through the service environment. Its variable name
must use the `Q_AGENT_HTTP_…_TOKEN` pattern with uppercase letters,
digits or underscores. The tool accepts 8–2048 letters, digits or
`._~-` characters. The service adds the Authorization header and filters
the token from the normal shell environment. Never put secrets in the
URL, tool arguments or chat. Host tools retain service account permissions.

## Request and result

Ask the agent to get the daily report. A matching tool call looks like

```json
{"endpoint":"reports","method":"GET","query":{"day":"2026-06-01"},"timeout_seconds":5}
```

Only the configured alias, methods and query key names appear in the
tool description. Up to eight query keys can be configured. Values are
strings up to 256 bytes each. The timeout is 1–15 seconds (default 10)
and starts after approval. POST, PUT, PATCH and DELETE accept an optional
`json` object. The method, full URL and serialized body together must fit
2,048 bytes. Review the complete preview before pressing the confirmation
button. Rejection, expiration, cancellation or restart invalidates the
pending action. The bot waits up to ten minutes within the task deadline.

A run permits four attempts, including at most one write proposal.
Connections use public IPv4 only, resolve once and connect directly to
the validated address on HTTPS port 443. No proxy, cookies, automatic
redirects or retries are used. A redirect is returned as a 3xx status.
If a write times out or disconnects, check the destination before making
another request. Cancellation cannot retract a dispatched write.

Results include the status code, selected headers (Content-Type,
Retry-After and Date), a text body and a truncation flag. The tool omits
binary bodies and bodies over 64 KiB. It shortens large text to fit an
8 KiB JSON result. JSON values and text pass through secret masking.
Masking is best effort. Response text is untrusted data sent to the model.
