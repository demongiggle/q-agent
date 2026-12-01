# Behavior inventory and frozen source-context baselines (#109)

Parent: #108 — Reduce the source context needed to maintain q-agent.
Base revision: `30f56b881786ad7397d82ca322454e28114df2e3` (`main`).
Tokenizer: `tiktoken==0.9.0`, `get_encoding("o200k_base").encode_ordinary(text)`.
Run `python3 scripts/measure-source-context.py --check --expanded` with
`tiktoken==0.9.0`. See §5 for reproducing from the pinned revision.
Expanded manifests: `python3 scripts/measure-source-context.py --expanded`

This file is the #109 handoff for tests and measurement. It maps every
externally observable flow to its owning package, enumerates entry points
from `go list ./...`, pins existing assertions, routes gaps to #110-#116,
and freezes six task-specific source-context baselines so #117-#123 can compare
before/after with the same counting rule.

## 1. Enumeration and entry points

`go list ./...` on the base revision:

```
q-agent/cmd/learning-review
q-agent/cmd/q-agent
q-agent/internal/agent
q-agent/internal/chatgptoauth
q-agent/internal/config
q-agent/internal/console
q-agent/internal/host
q-agent/internal/learning
q-agent/internal/llm
q-agent/internal/localtools
q-agent/internal/logging
q-agent/internal/maintenance
q-agent/internal/mcpclient
q-agent/internal/platform
q-agent/internal/process
q-agent/internal/redaction
q-agent/internal/runtime
q-agent/internal/sandbox
q-agent/internal/service
q-agent/internal/state
q-agent/internal/telegram
q-agent/internal/trust
q-agent/internal/update
q-agent/internal/workspace
```

736 `Test*` functions total on base `30f56b8` (737 with this PR's new `TestBehaviorInventoryComplete`; see §2 for package coverage). `internal/platform`
has no package-local tests; its route-key behavior is exercised through
`internal/runtime` and `internal/state` consumers.

### cmd/q-agent/main.go (composition root)

`mainRun` dispatches in order:

- `service log-run --log-path <abs> <cmd...>` → `logging.Run` (internal log supervisor).
- `service maintain --state-dir <abs> --id <id>` → `maintenance.Controller.Run`
  (9-minute armed-maintenance budget).
- `service ...` → `service.Run` (systemd unit install/manage).
- `update ...` → `update.Run` (version check, download, replace executable).
- `learning ...` → `runLearning` (`cmd/q-agent/learning.go`, learning CLI).
- `console.Run(args, ...)` → config get/check, models show/list/set/add/update/
  remove, login/logout, menus. Returns handled=true when the argv is a console
  command.
- `worker <id>` → `sandbox.Worker` (sandbox child entrypoint).
- `version`, `image build --config FILE`, `serve --config FILE`.

`serve` (`serveWithMaintenance`) is the long-lived path:

1. Linux-only guard, allowlist presence guard, Telegram token resolution.
2. ChatGPT OAuth preflight (`chatgptoauth.EnsureValid`, 30s timeout) when the
   `chatgpt` provider is configured; fail fast with `q-agent login chatgpt`
   guidance.
3. Provider key resolution (`provider.APIKey()` / file), redaction policy
   assembly (`redaction.New` + `configuredSecrets`), environment filtering.
4. Workspace selection: `workspace.HostManager` vs `workspace.Manager` +
   `sandbox.Resolve` + `checkMapping` (UID/GID mapping file pinned under
   state dir); tool factory `host.Runner` vs `sandbox.Runner`.
5. `state.Open`, `SetExecutionMode`, `bot.Me`, `bot.SyncCommands` (best
   effort), HTTP transport sharing, `Runtime{...}` wiring
   (`Providers`, `Tools`, `Sink=bot`, `Maintenance`), optional
   `NewLearningTopicExtractor`, scheduler start, maintenance readiness,
   delivery loop (`bot.Deliver`), polling loop (`bot.Updates(cursor+1)` →
   `telegram.ExtractTap` observe → `telegram.Normalize` → `Runtime.Handle`
   or `Store.Accept` for non-addressed updates).

### cmd/learning-review/main.go (offline ACA evaluation)

Pure offline tool, no network/kernel/service manager:

- `prepare --input FILE --output-dir DIR` → `prepare` (validate 1–200 pairs,
  blind A/B assignment via `crypto/rand`, write
  `packet.json`/`key.json`/`ratings-template.json`).
- `score --key FILE --ratings FILE` → `score` (recall-off/on totals, ties,
  research per usable answer / per accepted claim).

Owner test is `cmd/learning-review/main_test.go::TestBlindReviewRoundTrip`.

## 2. Package flow inventory

Conventions: inputs → owning package → outputs/side effects. “Owner” is the
named test file + exact test that pins the behavior today. “Caller” is the
cross-boundary consumer test when the assertion lives outside the owner.
Error/cancel/retry/restart/legacy variants are listed where applicable.
Skipped/opt-in checks name their prerequisite.

| Package | Externally observable flows | Inputs → outputs / side effects | Owner test file + exact test | Caller / notes |
|---|---|---|---|---|
| `cmd/q-agent` | serve startup, model-picker pagination, Telegram followup steering, maintenance lifecycle, learning CLI, config path, update CLI | CLI argv/env/files → exit code, stdout/stderr, store writes, HTTP fixtures | `models_test.go::TestServeModelsPaginationAndRouting`, `startup_test.go::TestServeModeResetFailureStopsBeforeNetworkWork`, `steer_test.go::TestServeTelegramFollowupSteersActiveTask`, `maintenance_integration_test.go::TestIntegrationMaintenanceLifecycle`, `learning_test.go::TestLearningSearchDeniesEgressBeforeCreatingRun` | Slow I/O; see §5 timeout discussion. `TestBehaviorInventoryComplete` (new, #109) guards inventory drift; existing `main_test.go::TestMappingMustBeComplete` guards sandbox mapping |
| `cmd/learning-review` | blind packet prepare/score | JSON study/ratings → packet/key/report JSON | `main_test.go::TestBlindReviewRoundTrip` | Offline only; no provider/network |
| `internal/agent` | `Run` tool loop, step budget, steering merge, fatal errors, multimodal input, redaction, progress callbacks | provider+tools fakes → answer, tool calls, usage, cancellation | `agent_test.go::TestFatalToolErrorStopsRun`, `steer_test.go::TestSteerContinuesAfterTextAnswer`, `continuation_test.go::TestFailureProgressBoundRedactionAndUncertainOutcome`, `steer_test.go::TestSteerBatchesConsumedBeforeSameRequestAreMerged` | Consumed by `internal/runtime` task execution |
| `internal/llm` | OpenAI/Anthropic/Ollama/ChatGPT/opencode wire, streaming, catalogs, reasoning/thinking, usage, auth refresh reuse, context windows | provider fixtures → request contract, parsed answer, catalog | `chatgpt_test.go::TestChatGPT401RefreshesOnceWithStaleReuse`, `chatgpt_test.go::TestChatGPTModelsCodexCatalog`, `ollama_learning_test.go::TestLearningOllamaDraftUsesOnlyOrderedExcerpts`, `responses_test.go::TestResponsesInputReplaysOutputAndToolResult` | `internal/chatgptoauth` refresh path reused by `chatgpt.go`; caller coverage needed for `ExchangeValidated` (0%) |
| `internal/runtime` (routing) | update admission, authorization, topic isolation, callbacks, media/files inbox, reply delivery, busy/queue/steer, shell prompts, maintenance gate | `platform.Message` → durable cursor, chat record, replies, provider/download counts | `runtime_test.go::TestAuthorizationAndDuplicates`, `settings_test.go::TestChatSettingsRoutingPersistenceAndDefaults`, `reply_test.go::TestTelegramReplyCommandsKeepTheirMeaning`, `shell_extend_test.go::TestShellPromptBlocksSteerUntilResolved`, `queue_test.go::TestQueuedDifferentTopicRunsAfterWithIsolatedHistory`, `steer_test.go::TestSteerDuringProvisioning` | `internal/platform/message.go` has no local tests; route keys covered here + `internal/state`. Race suite required for shell/queue paths |
| `internal/runtime` (digest/memory) | digest loop/retry, distill/batch/compact, note parsing, memory history assembly, recall, redaction, multibyte bounds | scripted provider + temp Store → entries, sources, notifications, `[]llm.Message` | `memory_issue34_test.go::TestStructuredDistillMerges`, `memory_pipeline_test.go::TestDigestRejectsForgetDuringModelAndPreservesConcurrentAppend`, `memory_pipeline_test.go::TestMemoryContextCompleteFormatWithinUTF8Budget`, `learning_recall_test.go::TestLearningRecallInInteractiveChat` | `internal/state` memory ledger is the commit boundary; see #111 |
| `internal/runtime` (schedules) | schedule tools create/list/delete, dispatch, retries/backoff, scheduled delivery | tool args + Store → ledger writes, pending runs, replies | `schedule_test.go::TestScheduleToolsCreateListDeleteScopeAndSystemPrompt`, `schedule_issue64_test.go::TestIssue64CreateConfirmRecreate` | Persistence owner is `internal/state`; see #110 |
| `internal/runtime` (learning) | night discovery/research, recall tool, permissions/leases, host bindings | conversation fixtures + Store → research runs, recall results | `learning_night_test.go::TestLearningNightDiscoversTopicsFromStatements`, `learning_night_test.go::TestLearningNightResearchReachesChatRecall`, `learning_tools_test.go::TestLearningRecallToolPolicyGating` | Repository owner is `internal/state`; see #116 |
| `internal/runtime` (misc) | models menus/pagination, settings, companion, proactive, live streaming, process/schedule integration, image/photo save | callbacks/commands → menus, history, outbox | `models_test.go::TestModelPickerPaginationAndSelection`, `settings_test.go::TestChatSettingsRoutingPersistenceAndDefaults`, `companion_test.go::TestCompanionDiagnosticsTimezoneAndIsolation`, `live_test.go::TestLiveReporterBatchesStreamAtParagraphBoundary` | Photo/file paths share inbox quota with `internal/sandbox` cleaners |
| `internal/state` (schedules) | recurrence (`nextOccurrence`/`daysInMonth`), scan/dedup/delivery, mixed-ID delete/tombstone/scrub, claim/finish/retry/recover, versioned/legacy JSON, retention | temp Store + synthetic schedules → next UTC instant, persisted run identity, partial results, reopened state | `schedule_test.go::TestScheduleMonthlyYearlyOccurrences`, `schedule_test.go::TestScheduleFailedAtomicScanDoesNotAdvance`, `schedule_issue64_test.go::TestIssue64WrongTopicAndPartialDelete`, `schedule_issue64_test.go::TestIssue64MigrationPreservesAndBackups` | Consumer: `internal/runtime/schedule_*_test.go`. Failed ledger write vs unreadable-memory paths need explicit matrix in #110 |
| `internal/state` (memory/journal) | append/forget/clear, epoch, truncation, quarantine, bound formatting, durable outbox, restart cursors | temp Store → entries, retry state, queued replies | `memory_test.go::TestMemoryAppendCap`, `journal_test.go::TestJournalSurvivesHistoryBoundsResetsAndRestart`, `journal_test.go::TestExchangeFaultRecoveryAtEveryWrite` | Consumer: `internal/runtime/memory_*_test.go`, `digest_test.go` |
| `internal/state` (learning repo) | concurrent writers/limit, night carryover, freshness/association, telemetry, privacy/export, claims/evolution | temp dirs + fakes → snapshots, runs, audits | `learning_repository_test.go::TestLearningRepositoryConcurrentWritersAndLimit`, `learning_freshness_test.go::TestLearningFreshnessAndAssociation`, `learning_structured_test.go::TestLearningTelemetryCountsRejectedToolRequest` | Consumers: `cmd/q-agent/learning_*_test.go`, `internal/runtime/learning_*_test.go`. `internal/platform` route keys traced through these callers. Flaky: `TestLearningSourcePolicyWorker` (see §5) |
| `internal/learning` | selection/curiosity/ranking, excerpt verification, window policy, keyword dedup | synthetic questions/conversations → selected topics, excerpts | `selection_test.go::TestFrontierSelectionUsesQuotaAndReallocates`, `excerpt_test.go::TestLearningExcerptVerifiesBytesAndPolicy`, `curiosity_test.go::TestRankQuestionAndConversationDedup` | Small local suite (7 tests); most behavior pinned in `internal/state` + `internal/llm` + `internal/runtime` callers |
| `internal/config` | TOML load/migrate/check/edit, defaults/normalization, MCP validation, provider/thinking/override resolution, allowlist migration, secret-free errors, 1 MiB boundary, unknown-field hints | TOML fixtures → `Config` + diagnostics + file effects | `mcp_test.go::TestMCPValidServers`, `mcp_test.go::TestMCPInvalidServers`, `migrate_test.go::TestMigrateMixedOldNewFails`, `edit_test.go::TestUpdateRejectedWithoutChangingFile`, `check_test.go::TestCheckValid` | Consumers: `internal/console/*_test.go`, `cmd/q-agent/*_test.go`. Two-section failure determinism is assigned to #112 |
| `internal/console` | dispatch/options/help, `--` literal handling, config get/check, models extras, menus, login/logout, JSON vs human output, stdout vs stderr, restart flag, sanitized URLs | fake stdin + buffers → exit handling, output bytes, file bytes before/after save/cancel | `console_test.go::TestOptionOrderingHelpAndLiteralValues`, `console_test.go::TestInteractiveSaveCancelAndEOF`, `check_test.go::TestConfigCheckValidHumanAndJSON`, `login_test.go::TestLoginRequiresTerminal` | `config.Update`/`Values`/`ParseValue` are the config boundary. `editExtraInteractive`/`removeExtraInteractive`/`listModelsInteractive`/`listModels` are 0% (see §4) |
| `internal/chatgptoauth` | authorize/callback/exchange, legacy errors, expiry/owner/mode checks, saved format, clear tokens, `GetValidTokens`/`RefreshAndSaveWithStale` concurrency/reread/typed errors | `Doer` seam + temp credential file → network counts, returned tokens, on-disk state | `oauth_refresh_test.go::TestRefreshAndSaveWithStaleReusesFresh`, `oauth_refresh_test.go::TestGetValidTokensSerializesConcurrentRefresh`, `oauth_refresh_test.go::TestExchangeRequiresIssuedClient`, `idtoken_test.go::TestVerifyIDTokenRoundTrip` | Consumers: `internal/llm/chatgpt*.go`, `internal/console/login.go`. `RefreshAndSaveWithStale` 16.7%, `ExchangeValidated` 0% (see §4) |
| `internal/telegram` | addressing, normalization, topic IDs, commands menu sync, delivery retry/resume, photo/file download/send, formatting/splitting, redaction | HTTP fixtures + temp Store → messages, outbox, files | `adapter_test.go::TestAddressing`, `client_test.go::TestDeliveryRetryAndResume`, `incoming_photo_test.go::TestDownloadPhoto`, `adapter_test.go::TestSplit`, `commands_test.go::TestDefaultCommandsMatchParser` | Consumer: `internal/runtime/*_test.go` drives adapter + delivery; 40 tests local |
| `internal/host` | shell/tools/web, concurrent dirs, restart, schemas | temp dirs → output, tool results | `host_test.go::TestHostConcurrentDirectoriesAndEnvironments`, `host_test.go::TestHostToolsAndRestart` | Consumer: `internal/runtime` task execution, `cmd/q-agent` host integration (`-run Host`) |
| `internal/sandbox` | isolation, session frames, MCP stdio/HTTP, web tools, inbox quota/perms, worker refusal | temp rootfs + fixtures → streams, exit codes, inbox state | `integration_test.go::TestIntegrationIsolationAndPackages`, `mcp_integration_test.go`, `mcp_stdio_test.go::TestMCPFrameCodecRoundTrip`, `inbox_test.go::TestWriteInboxDataQuotaDedupAndPerms` | Real sandbox needs provisioned Linux runner (`make integration`); `Q_AGENT_INTEGRATION=1` opt-in |
| `internal/mcpclient` | discovery, lifecycle, exec, transports (stdio/HTTP/SSE), redaction/truncation, schedule names, budgets | local fixtures → tools, results, errors | `lifecycle_test.go`, `exec_test.go::TestExecCallTimeoutRespected`, `http_test.go::TestHTTPTransportJSONRoundTrip`, `coverage52_test.go::TestCoverage52AgentRunClosesTaskLifetime` | 100 tests; consumer: `internal/runtime` (`TestMCPComposesWithScheduleToolsForAllTasks`) |
| `internal/localtools` | shell extend/kill/timeout, web fetch/bounds, learning fetch/reader/search, null truncation | temp dirs + HTTP fixtures → tool outputs | `tools_test.go`, `web_test.go::TestWebFetchHTMLTextAndBounds`, `learning_search_test.go::TestLearningSearchProvider`, `shell_extend_test.go::TestRunShellExtendContinuesSameProcess` | `TestWebLive` is live-network opt-in; `learning_*` consumed by state/runtime |
| `internal/process` | PTY sessions, screen/pagination/redaction, auth fixtures, task cleanup, cancellation | pty fixtures → screens, events | `manager_test.go::TestTaskCleanupIncludesSeparateJobGroups`, `manager_test.go::TestPTYPromptKeysResizeAndEOF` | Kernel/PTY-dependent; consumer: `internal/runtime/process_test.go` |
| `internal/redaction` | credential/env/payment/JSON/streaming/pem/interactive masking | synthetic secrets → masked text | `policy_test.go`, `payment_test.go::TestPaymentCardForms`, `environment_test.go::TestCredentialEnvironmentFilter` | Cross-cutting: every log/reply path; `FilterEnvironment` used in serve |
| `internal/maintenance` | detached helper, lifecycle, readiness, request gating, systemd maintenance | temp state dirs → gates, notices, helper procs | `maintenance_test.go::TestLifecycleOutcomes`, `detached_test.go::TestDetachedLifecycleOutcomes`, `systemd_integration_test.go` | Consumer: `cmd/q-agent/maintenance_integration_test.go`, `internal/runtime/maintenance_test.go` |
| `internal/update` | version compare, asset contract, download/replace, rollback, symlink/perms, no-downgrade | HTTP/file fixtures → executable bytes | `update_test.go::TestRunDownloadsAndReplacesExecutable`, `update_test.go::TestRunDoesNotDowngrade`, `archive_test.go::TestArchiveUpdaterInstallsOnlyExecutable` | CLI entry: `cmd/q-agent/update_test.go::TestUpdateCLI` |
| `internal/service` | unit render/install, foreign/symlink guards, existing-config preservation, arg validation | temp dirs → unit files | `service_test.go::TestInstallCreatesPrivateTemplateAndUserUnitOnly`, `service_test.go::TestRenderedUnitPassesSystemdParserWithSpecialPaths` | `TestIntegrationSystemdHostAndSandbox` needs systemd/host sandbox |
| `internal/workspace` | host provisioning, mapping checks, peek/skip sweeps, inbox roots | temp dirs → workspaces | `host_test.go::TestHostWorkspaceOwnershipAndPersistence`, `host_test.go::TestHostProvisionCancellationAndAbandonedStaging` | Consumer: `cmd/q-agent` serve startup |
| `internal/logging` | rotation, concurrent writers/supervisor, legacy helper | temp logs → rotated files | `rotation_test.go::TestDailyRotationIncludesExistingLog` | Consumer: `service log-run` path |
| `internal/trust` | suspicious-pattern guard, data-field wrapping | synthetic prompts → verdicts | `trust_test.go::TestSuspiciousRequiresAnActionAndAvoidsQuotedExamples` | Consumer: agent/tool boundary |
| `internal/platform` | `Message` route keys (`WorkspaceKey`, `ConversationKey`), chat/topic/user identity | — (no local tests) | Covered via `internal/runtime/runtime_test.go::TestAuthorizationAndDuplicates` + `internal/state` schedule/memory tests | Gap owner: #116. Add decision table or keep consumer-covered with explicit trace |

Skipped/opt-in matrix:

- `TestWebLive` (`internal/localtools`) needs live network and
  `Q_AGENT_WEB_LIVE_TEST=1`.
- Sandbox `TestIntegration*` require `Q_AGENT_INTEGRATION=1` + built worker
  (`make integration` on provisioned Linux).
- `TestIntegrationSystemdHostAndSandbox` needs a running systemd user manager,
  `Q_AGENT_SYSTEMD_INTEGRATION=1`, an absolute `Q_AGENT_WORKER` path to the static
  binary and the sandbox prerequisites for its sandbox case.
- The maintenance systemd probe needs a systemd user manager and
  `Q_AGENT_MAINTENANCE_SYSTEMD_TEST=1`.
- `TestLiveInteractiveApps` needs `Q_AGENT_PROCESS_LIVE_TEST=1` and installed
  Python, Vim and gh. Other PTY tests use local fixtures.
- Full parallel `go test ./...` is I/O-sensitive locally (fsync-heavy
  `internal/state` + `internal/runtime`); use `-p 1` serial reruns for the
  three timing-sensitive tests (see §5).

## 3. Six frozen baselines

Count each whole file independently using `tiktoken==0.9.0` and
`get_encoding("o200k_base").encode_ordinary(text)`. Sum the starting pair
and the additional files listed for each question. Use the same question and
level of verification when recording the after count.

| # | Maintenance question | Starting pair | Pair tokens | Test anchor | Short expected answer |
|---|---|---|---|---|---|
| 1 | Trace how a monthly schedule anchored on the 31st picks its next occurrence. | `internal/state/{schedule.go,schedule_test.go}` | 18,515 (`13159+5356`) | `internal/state/schedule_test.go::TestScheduleMonthlyYearlyOccurrences` | Use the original local day and time from `v.At`. Clamp the day to the last day of the candidate month. Skip a candidate if its hour or minute changes in a DST gap. Return the first UTC candidate strictly after the cutoff and at or after the anchor. A January 31 anchor returns to March 31 after February. |
| 2 | Trace how a fenced distillation result or numbered fallback list becomes memory entries. | `internal/runtime/{digest.go,memory_issue34_test.go}` | 11,904 (`10700+1204`) | `internal/runtime/memory_issue34_test.go::TestStructuredDistillMerges` | Try JSON first, then extract and try a bracketed array. Fallback splits lines and strips bullets or numeric list markers. It emits up to eight fact entries with importance 3 and extracted keys. The existing anchor checks direct JSON and merge behavior. Fence and numbered-list assertions are assigned to #111. |
| 3 | Trace the rules for accepting an MCP server URL while loading TOML. | `internal/config/{config.go,mcp_test.go}` | 14,160 (`12331+1829`) | `internal/config/mcp_test.go::TestMCPValidServers`, `internal/config/mcp_test.go::TestMCPInvalidServers` | Validation visits servers by sorted name. HTTP transport requires a URL with a host and no userinfo, command or args. HTTPS works on any host and plain HTTP is restricted to loopback. Stdio requires a command and an empty URL. |
| 4 | Trace when a 401 retry reuses a rotated credential and when it saves a refresh result. | `internal/chatgptoauth/{oauth.go,oauth_refresh_test.go}` | 14,015 (`10524+3491`) | `internal/chatgptoauth/oauth_refresh_test.go::TestRefreshAndSaveWithStaleReusesFresh`, `internal/llm/chatgpt_test.go::TestChatGPT401RefreshesOnceWithStaleReuse` | The provider passes the rejected access token to `RefreshAndSaveWithStale`. When the supplied token is nonempty and the newer stored token is fresh, reuse it. Otherwise recheck under both locks and, if reuse still fails, refresh and save the result on success. |
| 5 | Trace how global console options handle `--` and literal option-looking values. | `internal/console/{console.go,console_test.go}` | 15,456 (`9473+5983`) | `internal/console/console_test.go::TestOptionOrderingHelpAndLiteralValues` | Global options can appear before or after the action. With `--`, option scanning ends and the remaining arguments are passed on verbatim, including values such as `--json` and `--help`. |
| 6 | Trace which inbound commands bypass attachment handling and task admission. | `internal/runtime/{runtime.go,runtime_test.go}` | 9,035 (`6148+2887`) | `internal/runtime/runtime_test.go::TestAuthorizationAndDuplicates`, `internal/runtime/settings_test.go::TestChatSettingsRoutingPersistenceAndDefaults`, `internal/runtime/models_test.go::TestModelPickerPaginationAndSelection` | Update acceptance and authorization precede chat recording and callback dispatch. Callbacks and first-field commands (`/update`, `/restart`, `/provider`, `/model`, `/think`, `/max_steps`, `/settings`, `/companion`, `/memory`, `/remember`, `/forget`) return before attachments and admission. `/models` uses whole-message equality. The attachment stage downloads only for raw text without a leading slash. Other commands such as `/status` are routed later. |

| Task | Files added to the starting pair | Why they are needed | Frozen total |
|---|---|---|---:|
| Schedule | Starting pair covers the question | The recurrence function and short-month assertions are in the pair. | 18,515 |
| Digest | `internal/state/memory.go` | Defines the kind normalization and key extraction used by the parser. | 16,591 |
| Config | Starting pair covers the question | The load path, URL rules and fixtures are in the pair. | 14,160 |
| OAuth | `internal/llm/chatgpt.go`, `internal/llm/chatgpt_test.go` | Shows the 401 caller and its single-refresh assertion. | 21,453 |
| Console | Starting pair covers the question | The option parser and literal-value assertions are in the pair. | 15,456 |
| Routing | `internal/runtime/settings_test.go`, `internal/runtime/models_test.go` | Verifies first-field settings arguments and entry through bare `/models`. | 14,250 |

Sections 2 and 4 list wider regression tests for characterization and
implementation. Count those files only when they are needed to answer or
verify the same measured question.

## 4. Statement profiles and gap routing

Package-local profiles were collected serially (`go test -count=1
-coverprofile=...`). Totals: `internal/config` 81.7%, `internal/chatgptoauth`
54.3%, `internal/console` 52.0%, `internal/state` 76.1% (with one flaky
failure, see §5), `internal/runtime` 64.7% (partial: 5-minute package deadline
hit during parallel coverage; serial focused runs pass).

Route every gap to its characterization ticket (or #116 for non-six areas).
Start from these existing assertions, then add the missing branch:

| Area | Start with these existing assertions | Specific follow-up (owner) |
|---|---|---|
| Schedule (#110) | `TestScheduleFailedAtomicScanDoesNotAdvance`, `TestIssue64WrongTopicAndPartialDelete`, `TestScheduleMonthlyYearlyOccurrences` | Compare failed ledger writes with best-effort memory scrub after a successful delete. Pin `DeleteSchedulesMatching` (0%), `ForceRetryReady` (0%), `filterMatchingSchedules`/`FindMatchingSchedules` (0%), `ClaimRun` (65%), `ScheduleLedgerText` (70.7%). |
| Memory/digest (#111) | `TestDigestRejectsForgetDuringModelAndPreservesConcurrentAppend`, `TestMemoryContextRedactedFormattingMustFit` | Check exact ordered `[]llm.Message` for ledger+memory and unreadable-memory paths. Pin `truncateLedgerBlock`/`renderMemoryText`/`legacyRenderMemoryText` (0%), `scheduleLedgerMessage` (33.3%), `memoryHistory` (50%), `splitDigestFragments` (56.5%), `parseDistilledNotes` (69.2%). |
| Config (#112) | `TestMCPInvalidServers`, `TestMigrateMixedOldNewFails`, `TestUpdateRejectedWithoutChangingFile` | Pin first diagnostic and returned `Config` on a two-section error. Low: `sandboxReadiness`/`CallTimeoutDuration`/`checkKeyFile`/`readAPIKeyFile` (0%), `Load` (80.9%), `Check` (79.7%), `Update` (74.1%). |
| OAuth (#113) | `TestGetValidTokensSerializesConcurrentRefresh`, `TestRefreshAndSaveWithStaleReusesFresh` | `RefreshAndSaveWithStale` 16.7%, `ExchangeValidated` 0%, `GetValidToken`/`RefreshAndSave`/`ClearTokens`/`Exchange` wrappers 0%, `loopback.go` 0%, `FetchJWKS`/`Revoke` 0%. Trace caller coverage (`llm/chatgpt.go`, `console/login.go`) and add missing assertions. |
| Console (#114) | `TestOptionOrderingHelpAndLiteralValues`, `TestInteractiveSaveCancelAndEOF` | `editExtraInteractive`/`removeExtraInteractive`/`listModelsInteractive`/`listModels`/`Run`/`editModels` (0%), `loginChatGPT`/`exchangeValidated` (0%), `listProviderModels` (44.4%). Exercise real menu paths with fake stdin. |
| Routing (#115) | `TestAuthorizationAndDuplicates`, `TestTelegramReplyCommandsKeepTheirMeaning`, `TestShellPromptBlocksSteerUntilResolved` | Combine callbacks+command text+attachments in one input. Pin `queueTaskLocked` (0%), `drainQueuedLocked` (14.3%), `companionCommand` (18.5%), `Handle` (58.9%), `chatSettings` (59.8%), `withReplyContext` (44.4%), `parseShellDecision`/`requestShellExtend` (0%). |
| Other domains (#116) | `TestLearningRepositoryConcurrentWritersAndLimit`, `TestLearningNightResearchReachesChatRecall`, `TestBlindReviewRoundTrip` | Map repository through consumers. `internal/platform` has no local tests (trace via runtime/state). Low/consumer-covered: `RecentLearningTurns`/`ListLearningFrontier`/`RecentPublicLearning`/`Markdown`/`ExportPrivateLearning` (0%), `ChatModel`/`SetChatModel`/`WorkspaceRoute` (0%), `GetCompanion`/`SetCompanion` (0%), `RetryMemory` (0%). `internal/learning` (7 tests) relies on state/runtime/llm callers; `internal/process` PTY, `internal/sandbox` integration, and `internal/service` systemd paths keep deterministic decision/contract tests + explicit env residuals. |

## 5. Commands and results

From the root of this PR checkout, create a detached worktree for the base
and run the measurement script against it.

```sh
baseline_dir=$(mktemp -d)
git worktree add --detach "$baseline_dir" 30f56b881786ad7397d82ca322454e28114df2e3
python3 -m pip install "tiktoken==0.9.0"
python3 scripts/measure-source-context.py --root "$baseline_dir" --check --expanded
git worktree remove "$baseline_dir"
```

`--check` validates the starting-pair and task totals.
`python3 -m unittest discover -s scripts -p 'test_*.py'` checks the
measurement command's success and mismatch exits.

Hosted checks on the base (from planning): Go 1.27.x + stable + race all
passed. CI run:
`https://github.com/demongiggle/q-agent/actions/runs/45762636273`.

Local uncached suite is I/O-sensitive. Parallel
`go test -count=1 -timeout 5m -coverprofile=... ./...` timed out in the
model-picker flow (`cmd/q-agent`) and exhausted the 5-minute package deadline
in `internal/runtime` (`TestMaxStepsEnforcedForInteractiveAndScheduledTasks`
active at timeout) and `internal/state`
(`TestLearningFreshnessAndAssociation` active at timeout). CLI passed in a
separate serial run. Both full-suite retries were stopped after package-level
results.

Focused serial reruns pass (use a temporary checkout for historical runs;
each `-run` pattern is scoped to its owning package so no package runs an
empty match):

```
go test -p 1 -count=1 -timeout 5m -run '^TestServeModelsPaginationAndRouting$' ./cmd/q-agent
go test -p 1 -count=1 -timeout 5m -run '^TestMaxStepsEnforcedForInteractiveAndScheduledTasks$' ./internal/runtime
go test -p 1 -count=1 -timeout 5m -run '^TestLearningFreshnessAndAssociation$' ./internal/state
# ok cmd/q-agent (TestServeModelsPaginationAndRouting 4–6s)
# ok internal/runtime (TestMaxStepsEnforcedForInteractiveAndScheduledTasks ~16–28s)
# ok internal/state (TestLearningFreshnessAndAssociation ~15–25s)
```

Coverage commands (serial, one package at a time):

```
go test -count=1 -timeout 5m -coverprofile=/tmp/cover-config.out ./internal/config
go test -count=1 -timeout 5m -coverprofile=/tmp/cover-oauth.out ./internal/chatgptoauth
go test -count=1 -timeout 5m -coverprofile=/tmp/cover-console.out ./internal/console
go test -count=1 -timeout 10m -coverprofile=/tmp/cover-state.out ./internal/state
go test -count=1 -timeout 5m -coverprofile=/tmp/cover-runtime.out ./internal/runtime
for profile in /tmp/cover-*.out; do
  go tool cover -func="$profile" | sort -k3 -n
done
```

Known residual beyond the three planning-run timeouts:
`TestLearningSourcePolicyWorker` in `internal/state` is order/load-sensitive
locally. Single-subtest
`go test -count=1 -run '^TestLearningSourcePolicyWorker/authority_needs_exact_host$' ./internal/state`
passes (~3s), but full
`go test -count=1 -run '^TestLearningSourcePolicyWorker$' ./internal/state` intermittently
fails with `provider_failed` / `insufficient_independent_sources` and
`fetches = 0`, and the 10-minute `internal/state` coverage run reported this
failure with 76.1% statements. CI on the base revision passed, so treat this
as an environment-sensitive baseline flake to be owned by #116 (repository-wide
gaps), not as a #109 behavior change. Re-check it in isolation before
attributing any characterization failure to a regression.

The #109 PR runs `go vet ./...` and `make build` in CI along with the Go
inventory check and the Python measurement test.

## 6. Handoff to #110-#116

- #110 (schedule): start from §3 row 1 + §4 schedule row; verify with
  `go test -count=1 ./internal/state ./internal/runtime`.
- #111 (digest): start from §3 row 2 + §4 memory row; verify with
  `go test -count=1 ./internal/runtime ./internal/state`.
- #112 (config): start from §3 row 3 + §4 config row; verify with
  `go test -count=1 ./internal/config ./internal/console ./cmd/q-agent`.
- #113 (oauth): start from §3 row 4 + §4 oauth row; verify with
  `go test -count=1 ./internal/chatgptoauth ./internal/llm ./internal/console ./cmd/q-agent`.
- #114 (console): start from §3 row 5 + §4 console row; verify with
  `go test -count=1 ./internal/console ./cmd/q-agent`.
- #115 (routing): start from §3 row 6 + §4 routing row; verify with
  `go test -count=1 ./internal/runtime ./cmd/q-agent` (+ race for
  queue/steer/shell).
- #116 (other): start from §2 platform/learning/process/sandbox/service rows
  + §4 other row + `TestLearningSourcePolicyWorker` flake; verify with
  `go test -count=1 -timeout 5m ./...` + `make learning-acceptance`.

Done when every package has a mapped flow or named consumer test (see §2
table), all gaps have an owner (see §4), and a second reader can reproduce
all six measurements by running `--check` against the base checkout as in §5.

## 7. Cross-package verification for #116

| Contract | Assertion at its observable boundary |
| --- | --- |
| Stable workspace filenames, isolated topic histories and omitted input-only route data | `internal/platform/message_test.go::TestDurableRouteIdentity`, `internal/runtime/queue_test.go::TestQueuedDifferentTopicRunsAfterWithIsolatedHistory` |
| Frontier filtering and ordering, authorized conversation scope, private export/erasure and archived provenance | `internal/state/learning_frontier_test.go::TestLearningFrontierCandidateVisibilityAndOrder`, `cmd/q-agent/learning_test.go::TestLearningPrivateFrontierLifecycle`, `cmd/q-agent/learning_test.go::TestLearningFrontierUsesOnlyAuthorizedTopic`, `internal/state/learning_governance_test.go::TestLearningArchiveAndExport` |
| Recent public notes, local topic discovery, Markdown recall and evidence policy | `cmd/q-agent/learning_digest_test.go::TestLearningDigestUsesAuthorizedRecentNotes`, `internal/runtime/recent_test.go::TestLearningFromUnaddressedGroupMessages`, `internal/runtime/learning_recall_test.go::TestLearningRecallInInteractiveChat`, `internal/state/learning_source_policy_test.go::TestLearningSourcePolicyWorker` |
| Chat model changes, companion settings and workspace routing across restarts, durable memory retry | `internal/runtime/settings_test.go::TestChatSettingsRoutingPersistenceAndDefaults`, `internal/runtime/companion_test.go::TestCompanionFirstSweepDeliveryAndRestart`, `internal/runtime/companion_test.go::TestCompanionGlobalKillSwitchAndMenu`, `internal/runtime/memory_pipeline_test.go::TestDigestRetriesAndBackoffSurviveRestart` |
| Delivery cursor after restart, redacted tool output at provider boundary, update failure and maintenance rollback | `internal/telegram/client_test.go::TestDeliveryRetryAndResume`, `internal/agent/agent_test.go::TestToolOutputRedactedBeforeDirectProvider`, `internal/update/update_test.go::TestRunFailuresLeaveExecutableIntact`, `internal/maintenance/maintenance_test.go::TestLifecycleOutcomes` |
| Sandbox refusal, PTY input and cleanup, generated service unit | `internal/sandbox/worker_test.go::TestWorkerRefusesHostExecution`, `internal/process/manager_test.go::TestPTYPromptKeysResizeAndEOF`, `internal/process/manager_test.go::TestTaskCleanupIncludesSeparateJobGroups`, `internal/service/service_test.go::TestRenderedUnitPassesSystemdParserWithSpecialPaths` |

The HTTP and provider cases use fixtures. The opt-in matrix in section 2 gives the commands and prerequisites for kernel isolation, systemd and live-provider observations.

The [combined source-context results](source-context-results.md) give the six final decisions, file counts, focused test commands and verification results.
