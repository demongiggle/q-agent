# Source context after the six refactors

All six maintenance questions require fewer tokens on `f2e4bd9` than on `30f56b8`. The comparison uses the full task baselines frozen in #109. For digest, OAuth and routing those baselines include the additional lookup files identified in the inventory. Each count reads an entire file independently with tiktoken 0.9.0, `o200k_base` and `encode_ordinary`.

| Maintenance question | Before | After | Tokens saved | Reduction |
| --- | ---: | ---: | ---: | ---: |
| Monthly recurrence on the 31st | 18,515 | 8,883 | 9,632 | 52.0% |
| Fenced distillation or numbered fallback | 16,591 | 7,438 | 9,153 | 55.2% |
| MCP server URL during TOML loading | 14,160 | 7,452 | 6,708 | 47.4% |
| 401 retry after credential rotation | 21,453 | 19,603 | 1,850 | 8.6% |
| Global console options and literal values | 15,456 | 9,921 | 5,535 | 35.8% |
| Inbound commands before attachments and admission | 14,250 | 11,289 | 2,961 | 20.8% |

## Decisions and verification files

### Monthly recurrence on the 31st

Rebuild the local wall time from the original anchor in each candidate month. A January 31 schedule clamps to February 28 or 29, then returns to March 31. Select the first eligible UTC instant strictly after the cutoff. [Decision](../internal/state/schedule_recurrence.go) · [Test](../internal/state/schedule_test.go)

`go test -count=1 ./internal/state -run '^TestScheduleMonthlyYearlyOccurrences$'`

| File | Tokens |
| --- | ---: |
| [internal/state/schedule_recurrence.go](../internal/state/schedule_recurrence.go) | 999 |
| [internal/state/schedule.go](../internal/state/schedule.go) | 2,528 |
| [internal/state/schedule_test.go](../internal/state/schedule_test.go) | 5,356 |

### Fenced distillation or numbered fallback

Try the complete JSON, then the bracketed array inside the surrounding text. If both fail, strip bullet and number markers from each line. Emit up to eight dated facts with extracted keys and importance 3. [Decision](../internal/runtime/digest_notes.go) · [Test](../internal/runtime/memory_issue34_test.go)

`go test -count=1 ./internal/runtime -run '^TestDistilledFenceAndNumberedFallback$'`

| File | Tokens |
| --- | ---: |
| [internal/runtime/digest_notes.go](../internal/runtime/digest_notes.go) | 1,289 |
| [internal/runtime/memory_issue34_test.go](../internal/runtime/memory_issue34_test.go) | 1,462 |
| [internal/state/memory.go](../internal/state/memory.go) | 4,687 |

### MCP server URL during TOML loading

Load calls normalizeMCP after the feature sections. In sorted server order, HTTP transport requires a host, forbids userinfo and stdio fields, and accepts HTTPS or loopback HTTP. Stdio requires a command and an empty URL. [Decision](../internal/config/mcp.go) · [Test](../internal/config/mcp_test.go)

`go test -count=1 ./internal/config -run '^TestMCP(Valid|Invalid)Servers$'`

| File | Tokens |
| --- | ---: |
| [internal/config/config.go](../internal/config/config.go) | 3,078 |
| [internal/config/mcp.go](../internal/config/mcp.go) | 2,545 |
| [internal/config/mcp_test.go](../internal/config/mcp_test.go) | 1,829 |

### 401 retry after credential rotation

The provider passes the rejected bearer to RefreshAndSaveWithStale. A different current credential outside the refresh margin can be reused immediately. Otherwise reread under both locks and apply the same decision. Empty stale access forces refresh. A failed save returns an error. [Decision](../internal/chatgptoauth/refresh.go) · [Test](../internal/chatgptoauth/refresh_decisions_test.go)

`go test -count=1 ./internal/chatgptoauth -run '^TestRefreshDecisions$'`

| File | Tokens |
| --- | ---: |
| [internal/chatgptoauth/refresh.go](../internal/chatgptoauth/refresh.go) | 1,276 |
| [internal/chatgptoauth/refresh_decisions_test.go](../internal/chatgptoauth/refresh_decisions_test.go) | 833 |
| [internal/chatgptoauth/oauth.go](../internal/chatgptoauth/oauth.go) | 1,504 |
| [internal/chatgptoauth/refresh_lock.go](../internal/chatgptoauth/refresh_lock.go) | 819 |
| [internal/chatgptoauth/files.go](../internal/chatgptoauth/files.go) | 2,344 |
| [internal/chatgptoauth/oauth_refresh_test.go](../internal/chatgptoauth/oauth_refresh_test.go) | 3,616 |
| [internal/llm/chatgpt.go](../internal/llm/chatgpt.go) | 4,980 |
| [internal/llm/chatgpt_test.go](../internal/llm/chatgpt_test.go) | 2,808 |
| [internal/llm/openai_test.go](../internal/llm/openai_test.go) | 1,423 |

### Global console options and literal values

Scan options on either side of the action. A standalone double dash ends the global scan and passes the remaining arguments verbatim. Config set can therefore save a model named --json or --help. [Decision](../internal/console/console.go) · [Test](../internal/console/console_test.go)

`go test -count=1 ./internal/console -run '^TestOptionOrderingHelpAndLiteralValues$'`

| File | Tokens |
| --- | ---: |
| [internal/console/console.go](../internal/console/console.go) | 1,437 |
| [internal/console/console_test.go](../internal/console/console_test.go) | 6,066 |
| [internal/console/config_actions.go](../internal/console/config_actions.go) | 872 |
| [internal/console/invocation_contract_test.go](../internal/console/invocation_contract_test.go) | 1,546 |

### Inbound commands before attachments and admission

Accept the update, authorize the sender and record the chat. Dispatch callbacks first, then first-field maintenance, settings, companion and memory commands, then exact /models. Other slash-prefixed text skips downloads and continues to admission. This includes /models with an argument. [Decision](../internal/runtime/inbound.go) · [Test](../internal/runtime/inbound_contract_test.go)

`go test -count=1 ./internal/runtime -run '^TestInboundCommandPrecedence$'`

| File | Tokens |
| --- | ---: |
| [internal/runtime/inbound.go](../internal/runtime/inbound.go) | 1,151 |
| [internal/runtime/task_admission.go](../internal/runtime/task_admission.go) | 1,151 |
| [internal/runtime/runtime_test.go](../internal/runtime/runtime_test.go) | 2,914 |
| [internal/runtime/settings_test.go](../internal/runtime/settings_test.go) | 2,386 |
| [internal/runtime/models_test.go](../internal/runtime/models_test.go) | 2,829 |
| [internal/runtime/inbound_contract_test.go](../internal/runtime/inbound_contract_test.go) | 858 |

## Fixture replay

`a0d80ac` has the production Go code from `30f56b8` plus the characterization tests. On that checkout and the combined refactor, the following fixtures passed their original assertions.

| Observed result | Tests |
| --- | --- |
| CLI stdout and stderr, sorted offline model listings and exact saved or cancelled configuration bytes | `TestConsoleModelWriteOutput`, `TestModelsListUsesProviderNotCompletion`, `TestConsoleConfirmationFileBytes` |
| Distillation request messages, durable memory entries, notices and ordered context | `TestDigestBatchResponseContracts`, `TestMemoryHistoryLedgerAndReadFailures` |
| Synthetic secrets masked at the provider and storage boundaries | `TestToolOutputRedactedBeforeDirectProvider`, `TestPersistenceRedactionPrecedesUTF8Budget` |
| Legacy credential expiry, config migration and memory reopen | `TestLegacyExpiryAndIdentityMirrors`, `TestConfigLoadCheckMigrateAndEditLifecycle`, `TestMigrationNormalizesOnceWithoutImportingHistory` |
| Scheduled mixed-media delivery and Telegram reply cursor after restart | `TestScheduleRetryAndMixedDeliveryAcrossRestart`, `TestDeliveryRetryAndResume` |
| Cancelled tasks, refresh lock cancellation and replayed inbound updates | `TestCancelAndProvisioningFailure`, `TestRefreshWaitsForPathLock`, `TestInboundCommandPrecedence` |

The model-picker case `TestServeModelsPaginationAndRouting` passed in 0.54 s before and 0.58 s after in these runs. The source-policy worker also passed on both checkouts. The broader behavior matrices and the separately tracked console prompt issue are linked below.

[Repository inventory](behavior-inventory.md) · [Schedule](https://github.com/demongiggle/q-agent/issues/110) · [Memory](https://github.com/demongiggle/q-agent/issues/111) · [Config](https://github.com/demongiggle/q-agent/issues/112) · [OAuth](https://github.com/demongiggle/q-agent/issues/113) · [Console](https://github.com/demongiggle/q-agent/issues/114) · [Routing](https://github.com/demongiggle/q-agent/issues/115) · [Other packages](https://github.com/demongiggle/q-agent/issues/116) · [Extra-provider URL prompt](https://github.com/demongiggle/q-agent/issues/131)

## Reproduce the measurements

Run the measurement script from the verification revision with clean worktrees at the two measured revisions.

```sh
python3 -m venv /tmp/q-agent-token-env
/tmp/q-agent-token-env/bin/pip install tiktoken==0.9.0
git worktree add --detach /tmp/q-agent-before 30f56b8
git worktree add --detach /tmp/q-agent-after f2e4bd9
/tmp/q-agent-token-env/bin/python scripts/measure-source-context.py --root /tmp/q-agent-before --expanded --check
/tmp/q-agent-token-env/bin/python scripts/measure-source-context.py --root /tmp/q-agent-after --after --expanded --check
```

## Combined validation

The checks below ran on Linux amd64 with Go 1.27.0. The clean combined checkout `56aa5e5` and the final merge `f2e4bd9` have the same Git tree, `e0f86481a6bd24f9bb8a0373bb4da72767dd2113`. The token counts were replayed on a separate clean checkout of the final merge.

| Command | Result |
| --- | --- |
| `go test -json -count=1 -timeout 5m ./...` | All 24 packages passed |
| `go test -race -count=1 -timeout 5m ./...` | All 24 packages passed |
| `go vet ./...` and `make build` | Passed, static binary built |
| `make integration-host` | Host tools and mocked service passed |
| `make learning-acceptance` | All seven packages passed |
| `Q_AGENT_IMAGE="$HOME/.local/share/q-agent/images/debian-trixie.tar" Q_AGENT_WEB_INTEGRATION=1 make integration` | Real rootless isolation, package installation, MCP stdio, fail-closed transport, process sessions, web fixture and service passed |

The separately gated real systemd lifecycle, live interactive application and public-web tests were skipped. Their opt-in commands and prerequisites are in the [validation guide](VALIDATION.md) and [inventory](behavior-inventory.md). Provider and Telegram traffic in the behavior fixtures used local test transports.
