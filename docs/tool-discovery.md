# On-demand tool discovery

The default is `auto`. No configuration change is needed. Each task
estimates the cost of its authorized tool list after MCP setup and keeps
the decision for that task. Permission checks and the research lock
still apply on every call.

| Estimated full catalog | Automatic behavior |
| --- | --- |
| Below 3,000 tokens | Keep all tools native |
| 3,000 through 4,000 | Use discovery if the schema savings reach 30% |
| Above 4,000 | Use discovery if the compact list is smaller |

The estimate uses about 4.5 bytes per token of provider-neutral JSON,
calibrated against the fixtures below. It includes both discovery tools
in the compact list. Actual token counts depend on the model, language
and wire format. No tokenizer download or provider call is needed.

To override the default, set `tool_discovery = "always"` or
`tool_discovery = "never"` under `[limits]` and restart. Legacy TOML
booleans `true` and `false` still select those respective modes.

A lookup consumes a model step and shares the existing task timeout and
`max_steps` limit. There is no automatic step increase. Small catalogs or
tasks that regularly use deferred tools may cost more with discovery on.

## How a task uses tools

The provider receives the usual file, shell, process and web tools, plus
`memory_search`, [`update_plan`](tasks.md) and [`send_file`](file-delivery.md) where eligible. Other authorized tools, including MCP, [configured HTTP APIs](http-api.md), [document reading](document-reading.md), [glob and apply_patch](operations.md#workspace-patterns-and-multi-file-edits),
[Telegram interactions](operations.md#telegram-interactions), media uploads, [image generation](image-generation.md), [speech tools](speech.md), [transcript lookup](memory.md#searchable-transcripts), [time zones](operations.md#current-time-and-time-zones), schedules, approval requests, memory changes, [standing instructions](standing-instructions.md), [learning topics](learning.md#manage-learning-topics-in-chat) and learning recall, are available on demand.
MCP connection and catalog setup still happen at task startup.

For a schedule query the model can call `tool_search` with
`{"query":"schedule_list"}`. An exact name selects that tool. Otherwise
space-separated keywords match names and descriptions, with names given
higher priority. The result contains up to three complete definitions in
8 KiB. A definition too large for one result stays in the native list.
An empty array means no match.

On a subsequent step the model calls `tool_invoke` with
`{"name":"schedule_list","arguments":{}}`. The runtime checks the live
catalog and forwards the original call ID and nested arguments through
the usual executor. Changed schemas require a fresh lookup. Each task
starts with no loaded tools. Calls in the same response cannot use the
results of a lookup in that response.

A lookup grants no new permissions. The caller cannot invoke a hidden
name directly, nest another discovery call, or bypass Telegram confirmation.
After successful learning recall the entire toolbox remains locked.
Tool-free background flows stay tool-free.

## Cost experiment

The test uses the real provider adapters against local scripted servers.
It lists schedules with a fully enabled private-chat toolbox, first with
52 built-ins including image generation, speech and one configured HTTP API for a text-only model and then with 40 extra synthetic MCP-style schemas. With this catalog, auto enables discovery in both cases. Both
modes receive the same final result. Each discovery run searches once,
then invokes the tool. The native run calls it directly.

| Provider | Extra tools | Schema tokens per request, native → discovery | Total request tokens, native → discovery |
| --- | ---: | ---: | ---: |
| SIWC WebSocket | 0 | 5923 → 1618 | 15493 → 10756 |
| SIWC WebSocket | 40 | 8163 → 1618 | 19973 → 10756 |
| OpenAI Chat Completions | 0 | 6026 → 1645 | 15727 → 11193 |
| OpenAI Chat Completions | 40 | 8346 → 1645 | 20367 → 11193 |

The request count rose from two to three. The SIWC test verified
`previous_response_id` and one new input item on every continuation
(1/1 native, 2/2 discovery). HTTP requests carried full message history.
The tool array stayed identical between steps in each run. A WebSocket
failure still ends the request without replay or HTTP fallback.

The counts use o200k_base on compact request JSON with a fixed clock and
routing key. They measure outbound traffic including repeated settings,
schemas and tool results. Provider-side cache hits, generated tokens,
latency and dollar charges require live usage data. No paid inference
is needed to reproduce this comparison.

```sh
deps=$(mktemp -d)
npm install --prefix "$deps" --ignore-scripts --no-audit --no-fund js-tiktoken@1.0.21
Q_AGENT_DISCOVERY_TRACE=1 go test -count=1 -v ./internal/runtime -run '^TestDiscoveryProviderWire$' > "$deps/trace"
NODE_PATH="$deps/node_modules" node scripts/measure-tool-discovery.cjs < "$deps/trace"
```
