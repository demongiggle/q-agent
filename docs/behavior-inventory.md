# Behavior inventory and frozen source-context baselines (#109)

Parent: #108 — Reduce the source context needed to maintain q-agent.
Base revision: `30f56b881786ad7397d82ca322454e28114df2e3` (`main`).
Tokenizer: `tiktoken==0.9.0`, `get_encoding("o200k_base").encode_ordinary(text)`.
Reproduce: `python3 scripts/measure-source-context.py --check` (fails unless
`tiktoken.__version__ == "0.9.0"`).
Expanded manifests: `python3 scripts/measure-source-context.py --expanded`

This file is the #109 handoff for tests and measurement. It maps every
externally observable flow to its owning package, enumerates entry points
from `go list ./...`, pins existing assertions, routes gaps to #110-#116,
and freezes the six source-context baselines so #117-#123 can compare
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

736 `Test*` functions total on base `30f56b8` (737 with this PR's new `TestBehaviorInventoryComplete`; see §3 for per-package counts). `internal/platform`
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

Owner test: `TestBlindReviewRoundTrip` in `cmd/learning-review/main_test.go`.

## 2. Package flow inventory

Conventions: inputs → owning package → outputs/side effects. “Owner” is the
named test file + exact test that pins the behavior today. “Caller” is the
cross-boundary consumer test when the assertion lives outside the owner.
Error/cancel/retry/restart/legacy variants are listed where applicable.
Skipped/opt-in checks name their prerequisite.

| Package | Externally observable flows | Inputs → outputs / side effects | Owner test file + exact test | Caller / notes |
|---|---|---|---|---|
| `cmd/q-agent` | serve startup, model-picker pagination, Telegram followup steering, maintenance lifecycle, learning CLI, config path, update CLI | CLI argv/env/files → exit code, stdout/stderr, store writes, HTTP fixtures | `models_test.go::TestServeModelsPaginationAndRouting`, `startup_test.go::TestServeModeResetFailureStopsBeforeNetworkWork`, `steer_test.go::TestServeTelegramFollowupSteersActiveTask`, `maintenance_integration_test.go::TestIntegrationMaintenanceLifecycle`, `learning_test.go::TestLearningSearchDeniesEgressBeforeCreatingRun` | Slow I/O; see §5 timeout discussion. `TestBehaviorInventoryComplete` (new, #109) guards inventory drift; existing `TestMappingMustBeComplete` guards sandbox mapping |
| `cmd/learning-review` | blind packet prepare/score | JSON study/ratings → packet/key/report JSON | `main_test.go::TestBlindReviewRoundTrip` | Offline only; no provider/network |
| `internal/agent` | `Run` tool loop, step budget, steering merge, fatal errors, multimodal input, redaction, progress callbacks | provider+tools fakes → answer, tool calls, usage, cancellation | `agent_test.go::TestFatalToolErrorStopsRun`, `continuation_test.go::TestSteerContinuesAfterTextAnswer`, `progress_test.go::TestFailureProgressBoundRedactionAndUncertainOutcome`, `steer_test.go::TestSteerBatchesConsumedBeforeSameRequestAreMerged` | Consumed by `internal/runtime` task execution |
| `internal/llm` | OpenAI/Anthropic/Ollama/ChatGPT/opencode wire, streaming, catalogs, reasoning/thinking, usage, auth refresh reuse, context windows | provider fixtures → request contract, parsed answer, catalog | `chatgpt_test.go::TestChatGPT401RefreshesOnceWithStaleReuse`, `chatgpt_catalog_test.go::TestChatGPTModelsCodexCatalog`, `ollama_learning_test.go::TestLearningOllamaDraftUsesOnlyOrderedExcerpts`, `responses_test.go::TestResponsesInputReplaysOutputAndToolResult` | `internal/chatgptoauth` refresh path reused by `chatgpt.go`; caller coverage needed for `ExchangeValidated` (0%) |
| `internal/runtime` (routing) | update admission, authorization, topic isolation, callbacks, media/files inbox, reply delivery, busy/queue/steer, shell prompts, maintenance gate | `platform.Message` → durable cursor, chat record, replies, provider/download counts | `runtime_test.go::TestAuthorizationAndDuplicates`, `reply_test.go::TestTelegramReplyCommandsKeepTheirMeaning`, `shell_extend_test.go::TestShellPromptBlocksSteerUntilResolved`, `queue_test.go::TestQueuedDifferentTopicRunsAfterWithIsolatedHistory`, `steer_test.go::TestSteerDuringProvisioning` | `internal/platform/message.go` has no local tests; route keys covered here + `internal/state`. Race suite required for shell/queue paths |
| `internal/runtime` (digest/memory) | digest loop/retry, distill/batch/compact, note parsing, memory history assembly, recall, redaction, multibyte bounds | scripted provider + temp Store → entries, sources, notifications, `[]llm.Message` | `memory_issue34_test.go::TestStructuredDistillMerges`, `digest_test.go::TestDigestRejectsForgetDuringModelAndPreservesConcurrentAppend`, `memory_pipeline_test.go::TestMemoryContextCompleteFormatWithinUTF8Budget`, `learning_recall_test.go::TestLearningRecallInInteractiveChat` | `internal/state` memory ledger is the commit boundary; see #111 |
| `internal/runtime` (schedules) | schedule tools create/list/delete, dispatch, retries/backoff, scheduled delivery | tool args + Store → ledger writes, pending runs, replies | `schedule_test.go::TestScheduleToolsCreateListDeleteScopeAndSystemPrompt`, `schedule_issue64_test.go::TestIssue64CreateConfirmRecreate` | Persistence owner is `internal/state`; see #110 |
| `internal/runtime` (learning) | night discovery/research, recall tool, permissions/leases, host bindings | conversation fixtures + Store → research runs, recall results | `learning_night_test.go::TestLearningNightDiscoversTopicsFromStatements`, `learning_night_test.go::TestLearningNightResearchReachesChatRecall`, `learning_tools_test.go::TestLearningRecallToolPolicyGating` | Repository owner is `internal/state`; see #116 |
| `internal/runtime` (misc) | models menus/pagination, settings, companion, proactive, live streaming, process/schedule integration, image/photo save | callbacks/commands → menus, history, outbox | `models_test.go::TestModelPickerPaginationAndSelection`, `settings_test.go::TestChatSettingsRoutingPersistenceAndDefaults`, `companion_test.go::TestCompanionDiagnosticsTimezoneAndIsolation`, `live_test.go::TestLiveReporterBatchesStreamAtParagraphBoundary` | Photo/file paths share inbox quota with `internal/sandbox` cleaners |
| `internal/state` (schedules) | recurrence (`nextOccurrence`/`daysInMonth`), scan/dedup/delivery, mixed-ID delete/tombstone/scrub, claim/finish/retry/recover, versioned/legacy JSON, retention | temp Store + synthetic schedules → next UTC instant, persisted run identity, partial results, reopened state | `schedule_test.go::TestScheduleMonthlyYearlyOccurrences`, `schedule_test.go::TestScheduleFailedAtomicScanDoesNotAdvance`, `schedule_issue64_test.go::TestIssue64WrongTopicAndPartialDelete`, `schedule_issue64_test.go::TestIssue64MigrationPreservesAndBackups` | Consumer: `internal/runtime/schedule_*_test.go`. Failed ledger write vs unreadable-memory paths need explicit matrix in #110 |
| `internal/state` (memory/journal) | append/forget/clear, epoch, truncation, quarantine, bound formatting, durable outbox, restart cursors | temp Store → entries, retry state, queued replies | `memory_test.go::TestMemoryAppendCap`, `journal_test.go::TestJournalSurvivesHistoryBoundsResetsAndRestart`, `execution_test.go::TestExchangeFaultRecoveryAtEveryWrite` | Consumer: `internal/runtime/memory_*_test.go`, `digest_test.go` |
| `internal/state` (learning repo) | concurrent writers/limit, night carryover, freshness/association, telemetry, privacy/export, claims/evolution | temp dirs + fakes → snapshots, runs, audits | `learning_repository_test.go::TestLearningRepositoryConcurrentWritersAndLimit`, `learning_freshness_test.go::TestLearningFreshnessAndAssociation`, `learning_telemetry_test.go::TestLearningTelemetryCountsRejectedToolRequest` | Consumers: `cmd/q-agent/learning_*_test.go`, `internal/runtime/learning_*_test.go`. `internal/platform` route keys traced through these callers. Flaky: `TestLearningSourcePolicyWorker` (see §5) |
| `internal/learning` | selection/curiosity/ranking, excerpt verification, window policy, keyword dedup | synthetic questions/conversations → selected topics, excerpts | `selection_test.go::TestFrontierSelectionUsesQuotaAndReallocates`, `excerpt_test.go::TestLearningExcerptVerifiesBytesAndPolicy`, `keyword_test.go::TestRankQuestionAndConversationDedup` | Small local suite (7 tests); most behavior pinned in `internal/state` + `internal/llm` + `internal/runtime` callers |
| `internal/config` | TOML load/migrate/check/edit, defaults/normalization, MCP validation, provider/thinking/override resolution, allowlist migration, secret-free errors, 1 MiB boundary, unknown-field hints | TOML fixtures → `Config` + diagnostics + file effects | `mcp_test.go::TestMCPValidServers`, `mcp_test.go::TestMCPInvalidServers`, `migrate_test.go::TestMigrateMixedOldNewFails`, `edit_test.go::TestUpdateRejectedWithoutChangingFile`, `check_test.go::TestCheckValid` | Consumers: `internal/console/*_test.go`, `cmd/q-agent/*_test.go`. Two-section failure determinism pinned in #112 |
| `internal/console` | dispatch/options/help, `--` literal handling, config get/check, models extras, menus, login/logout, JSON vs human output, stdout vs stderr, restart flag, sanitized URLs | fake stdin + buffers → exit handling, output bytes, file bytes before/after save/cancel | `console_test.go::TestOptionOrderingHelpAndLiteralValues`, `console_test.go::TestInteractiveSaveCancelAndEOF`, `check_test.go::TestConfigCheckValidHumanAndJSON`, `login_test.go::TestLoginRequiresTerminal` | `config.Update`/`Values`/`ParseValue` are the config boundary. `editExtraInteractive`/`removeExtraInteractive`/`listModelsInteractive`/`listModels` are 0% (see §4) |
| `internal/chatgptoauth` | authorize/callback/exchange, legacy errors, expiry/owner/mode checks, saved format, clear tokens, `GetValidTokens`/`RefreshAndSaveWithStale` concurrency/reread/typed errors | `Doer` seam + temp credential file → network counts, returned tokens, on-disk state | `oauth_refresh_test.go::TestRefreshAndSaveWithStaleReusesFresh`, `oauth_refresh_test.go::TestGetValidTokensSerializesConcurrentRefresh`, `oauth_test.go::TestExchangeRequiresIssuedClient`, `idtoken_test.go::TestVerifyIDTokenRoundTrip` | Consumers: `internal/llm/chatgpt*.go`, `internal/console/login.go`. `RefreshAndSaveWithStale` 16.7%, `ExchangeValidated` 0% (see §4) |
| `internal/telegram` | addressing, normalization, topic IDs, commands menu sync, delivery retry/resume, photo/file download/send, formatting/splitting, redaction | HTTP fixtures + temp Store → messages, outbox, files | `adapter_test.go::TestAuthorizationAndDuplicates` (via runtime), `delivery tests::TestDeliveryRetryAndResume`, `photo_test.go::TestDownloadPhoto`, `format_test.go::TestSplit`, `commands_test.go::TestDefaultCommandsMatchParser` | Consumer: `internal/runtime/*_test.go` drives adapter + delivery; 40 tests local |
| `internal/host` | shell/tools/web, concurrent dirs, restart, schemas | temp dirs → output, tool results | `host_test.go::TestHostConcurrentDirectoriesAndEnvironments`, `host_test.go::TestHostToolsAndRestart` | Consumer: `internal/runtime` task execution, `cmd/q-agent` host integration (`-run Host`) |
| `internal/sandbox` | isolation, session frames, MCP stdio/HTTP, web tools, inbox quota/perms, worker refusal | temp rootfs + fixtures → streams, exit codes, inbox state | `integration_test.go::TestIntegrationIsolationAndPackages`, `mcp_integration_test.go`, `stream_test.go::TestMCPFrameCodecRoundTrip`, `inbox_test.go::TestWriteInboxDataQuotaDedupAndPerms` | Real sandbox needs provisioned Linux runner (`make integration`); `Q_AGENT_INTEGRATION=1` opt-in |
| `internal/mcpclient` | discovery, lifecycle, exec, transports (stdio/HTTP/SSE), redaction/truncation, schedule names, budgets | local fixtures → tools, results, errors | `lifecycle_test.go`, `exec_test.go::TestExecCallTimeoutRespected`, `http_test.go::TestHTTPTransportJSONRoundTrip`, `coverage52_test.go::TestCoverage52AgentRunClosesTaskLifetime` | 100 tests; consumer: `internal/runtime` (`TestMCPComposesWithScheduleToolsForAllTasks`) |
| `internal/localtools` | shell extend/kill/timeout, web fetch/bounds, learning fetch/reader/search, null truncation | temp dirs + HTTP fixtures → tool outputs | `tools_test.go`, `web_test.go::TestWebFetchHTMLTextAndBounds`, `learning_search_test.go::TestLearningSearchProvider`, `shell_extend_test.go::TestRunShellExtendContinuesSameProcess` | `TestWebLive` is live-network opt-in; `learning_*` consumed by state/runtime |
| `internal/process` | PTY sessions, screen/pagination/redaction, auth fixtures, task cleanup, cancellation | pty fixtures → screens, events | `manager_test.go::TestTaskCleanupIncludesSeparateJobGroups`, `interactive_test.go::TestPTYPromptKeysResizeAndEOF` | Kernel/PTY-dependent; consumer: `internal/runtime/process_test.go` |
| `internal/redaction` | credential/env/payment/JSON/streaming/pem/interactive masking | synthetic secrets → masked text | `policy_test.go`, `payment_test.go::TestPaymentCardForms`, `environment_test.go::TestCredentialEnvironmentFilter` | Cross-cutting: every log/reply path; `FilterEnvironment` used in serve |
| `internal/maintenance` | detached helper, lifecycle, readiness, request gating, systemd maintenance | temp state dirs → gates, notices, helper procs | `maintenance_test.go::TestLifecycleOutcomes`, `detached_test.go::TestDetachedLifecycleOutcomes`, `systemd_integration_test.go` | Consumer: `cmd/q-agent/maintenance_integration_test.go`, `internal/runtime/maintenance_test.go` |
| `internal/update` | version compare, asset contract, download/replace, rollback, symlink/perms, no-downgrade | HTTP/file fixtures → executable bytes | `update_test.go::TestRunDownloadsAndReplacesExecutable`, `update_test.go::TestRunDoesNotDowngrade`, `archive_test.go::TestArchiveUpdaterInstallsOnlyExecutable` | CLI entry: `cmd/q-agent/update_test.go::TestUpdateCLI` |
| `internal/service` | unit render/install, foreign/symlink guards, existing-config preservation, arg validation | temp dirs → unit files | `service_test.go::TestInstallCreatesPrivateTemplateAndUserUnitOnly`, `service_test.go::TestRenderedUnitPassesSystemdParserWithSpecialPaths` | `TestIntegrationSystemdHostAndSandbox` needs systemd/host sandbox |
| `internal/workspace` | host provisioning, mapping checks, peek/skip sweeps, inbox roots | temp dirs → workspaces | `workspace_test.go::TestHostWorkspaceOwnershipAndPersistence`, `host_test.go::TestHostProvisionCancellationAndAbandonedStaging` | Consumer: `cmd/q-agent` serve startup |
| `internal/logging` | rotation, concurrent writers/supervisor, legacy helper | temp logs → rotated files | `rotation_test.go::TestDailyRotationIncludesExistingLog` | Consumer: `service log-run` path |
| `internal/trust` | suspicious-pattern guard, data-field wrapping | synthetic prompts → verdicts | `trust_test.go::TestSuspiciousRequiresAnActionAndAvoidsQuotedExamples` | Consumer: agent/tool boundary |
| `internal/platform` | `Message` route keys (`WorkspaceKey`, `ConversationKey`), chat/topic/user identity | — (no local tests) | Covered via `internal/runtime/runtime_test.go::TestAuthorizationAndDuplicates` + `internal/state` schedule/memory tests | Gap owner: #116. Add decision table or keep consumer-covered with explicit trace |

Skipped/opt-in matrix:

- `TestWebLive` (`internal/localtools`) requires live network.
- Sandbox `TestIntegration*` require `Q_AGENT_INTEGRATION=1` + built worker
  (`make integration` on provisioned Linux).
- `TestIntegrationSystemdHostAndSandbox` requires systemd + host/sandbox.
- PTY/process tests require Linux pty; Windows/macOS paths are build-tagged
  (`*_other.go`).
- Full parallel `go test ./...` is I/O-sensitive locally (fsync-heavy
  `internal/state` + `internal/runtime`); use `-p 1` serial reruns for the
  three timing-sensitive tests (see §5).

## 3. Six frozen baselines

Counting rule: each file counted independently with
`tiktoken==0.9.0 o200k_base encode_ordinary`, summed per pair.
`scripts/measure-source-context.py --check` reproduces all six totals.

| # | Maintenance question | Starting pair | Frozen tokens | Test anchor | Short expected answer |
|---|---|---|---|---|---|
| 1 | Monthly schedule anchored on the 31st | `internal/state/{schedule.go,schedule_test.go}` | 18,515 (`13159+5356`) | `TestScheduleMonthlyYearlyOccurrences` | Re-anchor every occurrence to `v.At`: clamp day to `daysInMonth`, skip nonexistent DST wall times (hour/min mismatch → next month), fire ambiguous times once, return to the 31st after February. |
| 2 | Fenced distill result / numbered fallback → memory | `internal/runtime/{digest.go,memory_issue34_test.go}` | 11,904 (`10700+1204`) | `TestStructuredDistillMerges` | Prefer strict JSON; tolerate fences via `extractBracketJSON`; else split lines, strip bullets/`1.`/`1)`, cap 8 entries as `kind=fact importance=3` with extracted keys. |
| 3 | MCP server URL rules while loading TOML | `internal/config/{config.go,mcp_test.go}` | 14,160 (`12331+1829`) | `TestMCPValidServers` / `TestMCPInvalidServers` | Sorted-name deterministic errors; `http` needs URL, `stdio` needs command (mutually exclusive); URL must be `https` anywhere or `http` on loopback (`127/8`, `::1`, `localhost`); never userinfo; timeouts defaulted then bounded to 10m. |
| 4 | 401 retry reuse vs save | `internal/chatgptoauth/{oauth.go,oauth_refresh_test.go}` | 14,015 (`10524+3491`) | `TestRefreshAndSaveWithStaleReusesFresh` | Fast path returns fresh tokens lock-free; stale path re-reads under per-path+file locks; 401 helper reuses already-rotated credential when `staleAccess` no longer matches, otherwise refreshes once and atomically saves; typed `invalid_grant`/plan-scope errors force re-login. |
| 5 | Global console `--` / literal values | `internal/console/{console.go,console_test.go}` | 15,456 (`9473+5983`) | `TestOptionOrderingHelpAndLiteralValues` | `options()` accepts globals before/after the action; `--` ends option parsing and preserves the remainder verbatim (including `--`-looking model names/values); `--json`/`--config` are the only globals. |
| 6 | Inbound commands bypassing attachments/task admission | `internal/runtime/{runtime.go,runtime_test.go}` | 9,035 (`6148+2887`) | `TestAuthorizationAndDuplicates` | `Accept` → `allowed` → chat record → callback/command dispatch happens before file/photo inbox and busy/queue admission. Exact-text commands (`/update`, `/restart`, `/provider`, `/model`, `/think`, `/max_steps`, `/settings`, `/companion`, `/memory`, `/remember`, `/forget`, `/models`) and callbacks never reach attachment handling; only non-`/` text with photos/files reaches `savePhotos`/`saveFiles`. |

Complete manifests on the base revision (starting pair is necessary but not
sufficient). Totals via `--expanded`:

- Schedule complete (31,857): `state/schedule.go`, `state/schedule_test.go`,
  `state/schedule_issue64_test.go`, `runtime/schedule.go`,
  `runtime/schedule_issue64_test.go`, `runtime/schedule_test.go`.
  Adds failed-ledger vs memory-scrub, tombstone/confirm, live-cap, and
  runtime tool/delivery branches.
- Digest complete (28,905): `runtime/digest.go`,
  `runtime/memory_issue34_test.go`, `runtime/digest_test.go`,
  `runtime/memory_pipeline_test.go`, `runtime/learning_recall_test.go`,
  `state/memory.go`, `state/memory_test.go`.
  Adds retry/eviction, ledger+memory ordering, redaction/UTF-8 bounds, and
  interactive recall consumer.
- Config complete (25,052): `config/config.go`, `config/mcp_test.go`,
  `config/config_test.go`, `config/override_test.go`, `config/migrate_test.go`,
  `config/edit_test.go`, `config.example.toml`.
  Adds two-section determinism, migration/compat, edit writeback, and
  example defaults.
- OAuth complete (21,338): `chatgptoauth/oauth.go`,
  `chatgptoauth/oauth_refresh_test.go`, `chatgptoauth/oauth_test.go`,
  `chatgptoauth/loopback.go`, `llm/chatgpt.go`.
  Adds authorize/callback/exchange, file/mode checks, and 401 caller contract.
- Console complete (20,097): `console/console.go`,
  `console/console_test.go`, `console/check_test.go`,
  `console/override_test.go`, `console/login_test.go`, `docs/console.md`.
  Adds get/check, JSON/human ordering, terminal gating, and login/logout.
- Routing complete (20,105): `runtime/runtime.go`,
  `runtime/runtime_test.go`, `runtime/reply_test.go`,
  `runtime/files_test.go`, `runtime/queue_test.go`, `runtime/steer_test.go`,
  `runtime/shell_extend_test.go`, `platform/message.go`.
  Adds combined callback+text+attachment, exact-vs-prefix matching, reply
  folding, and busy/shell admission.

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

Base:

```
git rev-parse HEAD  # 30f56b881786ad7397d82ca322454e28114df2e3
go version          # go1.27.0 linux/amd64
go list ./...       # 24 packages (see §1)
pip install "tiktoken==0.9.0"
python3 scripts/measure-source-context.py --check   # six OK
python3 scripts/measure-source-context.py --expanded
```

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
go tool cover -func=/tmp/cover-*.out | sort -k3 -n
```

Known residual beyond the three planning-run timeouts:
`TestLearningSourcePolicyWorker` in `internal/state` is order/load-sensitive
locally. Single-subtest
`go test -count=1 -run '^TestLearningSourcePolicyWorker/authority_needs_exact_host$'`
passes (~3s), but full
`go test -count=1 -run '^TestLearningSourcePolicyWorker$'` intermittently
fails with `provider_failed` / `insufficient_independent_sources` and
`fetches = 0`, and the 10-minute `internal/state` coverage run reported this
failure with 76.1% statements. CI on the base revision passed, so treat this
as an environment-sensitive baseline flake to be owned by #116 (repository-wide
gaps), not as a #109 behavior change. Re-check it in isolation before
attributing any characterization failure to a regression.

`go vet ./...` and `make build` are required on the #109 PR; no production
code is changed here (docs + measurement script only).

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
all six measurements with `scripts/measure-source-context.py --check` on the
base commit.
