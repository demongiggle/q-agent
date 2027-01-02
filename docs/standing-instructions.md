# Standing instructions

In an authorized private Telegram chat, ask “以後 Telegram 語音一律用離線模型”.
The agent can use `standing_instruction` to propose an enforced speech rule.
Check that the preview says **強制限制** and names local speech processing.
Only the requesting user's Telegram button applies a change. A text reply,
an ordinary memory entry or a model saying “remembered” cannot activate it.

Use `/rules speech offline_only` for the same preview without a model call.
If no [local models](speech.md#offline-speech) are configured, this blocks
cloud speech and leaves the missing functions unavailable. It never downloads
a model, grants access to a tool, changes the chat model or retries online.

## Manage rules

| Telegram command | Effect after confirmation |
| --- | --- |
| `/rules` | Show active rules and their numbers immediately |
| `/rules speech offline_only` | Allow only configured local whisper.cpp and Piper for built-in speech |
| `/rules speech disable` | Block both speech tools, including local processing |
| `/rules image disable` | Block `image_generate` |
| `/rules web disable` | Block `web_search` and `web_fetch` |
| `/rules http disable` | Block `http_request` |
| `/rules remove 1` | Remove the displayed rule after reviewing its exact contents |

Each change uses a single-use, ten-minute approval bound to the chat, topic,
user and version of the list. Check `/rules` again after editing. To change a
rule, add the stronger restriction before removing the weaker one. Disabling
speech takes precedence over offline-only. Removing the last restriction
restores the configured behavior, including paid service eligibility.
An operator setting of `provider = "offline"` always prevents OpenAI speech.

## Guidance and enforcement

Ask “以後寫摘要請先列出決策” to propose free-text guidance. The agent can
list rules, add one or request removal by number. For example, a proposal
for this request uses the following tool arguments.

```json
{"action":"add","scope":"general","mode":"guidance","text":"寫摘要時先列出決策"}
```

Guidance can target general, speech, image, web or http. It appears as
user-level context for the chat model, including scheduled agent turns.
The model interprets the scope. Guidance is advisory and cannot authorize
actions. Use the structured restrictions above for runtime enforcement.
The model cannot create a new enforcement mechanism from arbitrary prose.

Rules apply to all topics of one private chat. They are stored separately
in `instructions/<workspace-key>.json` under the state directory. There are
up to eight entries with up to 384 UTF-8 bytes per guidance entry. They stay
outside the memory budget, nightly summaries and expiry. They survive
restart, `/new`, `/forget` and disabling memory. Existing preferences and
pinned notes remain unchanged. Unreadable rule files block the covered tools.

The runtime checks the named built-in tools at dispatch, including calls
through tool discovery. These settings do not isolate the host or police
other paths such as shell commands, MCP services, separate background
learning jobs or the chat provider itself. They cannot retract a request
already sent. Use network access controls for complete outbound isolation.
