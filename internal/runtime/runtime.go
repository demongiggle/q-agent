// Package runtime coordinates authorization, tool execution, and history.
package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"q-agent/internal/agent"
	"q-agent/internal/config"
	"q-agent/internal/host"
	"q-agent/internal/learning"
	"q-agent/internal/llm"
	"q-agent/internal/mcpclient"
	"q-agent/internal/platform"
	"q-agent/internal/process"
	"q-agent/internal/redaction"
	"q-agent/internal/sandbox"
	"q-agent/internal/state"
	"q-agent/internal/telegram"
)

type Workspaces interface {
	Ensure(context.Context, platform.Message) (string, error)
}
type ProviderFactory func(state.Conversation) (llm.Provider, error)

func closeProvider(p llm.Provider) {
	if closer, ok := p.(io.Closer); ok {
		_ = closer.Close()
	}
}

type ToolFactory func(string) agent.Tools
type Sink interface {
	Typing(context.Context, platform.Message) error
}
type Maintenance interface {
	Request(context.Context, string, platform.Message) error
	Busy() bool
}
type task struct {
	parent        context.Context
	updateID      int64
	topic         int64
	user          int64
	ctx           context.Context
	cancel        context.CancelFunc
	userCancelled bool
	stopping      bool
	finishing     bool
	pending       []platform.Message
	wake          chan struct{}
	interactive   func()
	// shellTimeout is the per-chat shell window captured when the task starts.
	shellTimeout time.Duration
}
type Runtime struct {
	Config            config.Config
	Learning          learning.Config
	Store             *state.Store
	Workspaces        Workspaces
	Providers         ProviderFactory
	Tools             ToolFactory
	Sink              Sink
	Options           agent.Options
	Report            func(error)
	Maintenance       Maintenance
	Version           string
	mu                sync.Mutex
	active            map[string]task
	queued            []platform.Message
	shellPrompts      map[string]*shellDecision
	wg                sync.WaitGroup
	closed            bool
	modelMenus        map[string]modelMenu
	providerMenus     map[string]providerMenu
	companionMenus    map[string]companionMenu
	questions         map[string]*question
	approvals         map[string]pendingApproval
	scheduleCancel    context.CancelFunc
	scheduleDone      chan struct{}
	scheduleWake      chan struct{}
	nightResearch     bool
	digestCancel      context.CancelFunc
	digestDone        chan struct{}
	digestWake        chan struct{}
	digestMu          sync.Mutex
	digestRetries     map[string]digestRetry
	digestGlobalRetry state.MemoryRetry
	inboxCancel       context.CancelFunc
	inboxDone         chan struct{}
	proactiveCancel   context.CancelFunc
	proactiveDone     chan struct{}
	proactiveMu       sync.Mutex
	now               func() time.Time // Shared clock for current time and schedule tools.
}

func (r *Runtime) report(err error) {
	if err != nil && r.Report != nil {
		r.Report(err)
	}
}

// logf writes to the console only via Options.Logger. It never reaches
// Telegram: Telegram output flows only through Store.Queue in reply().
func (r *Runtime) logf(format string, args ...any) {
	if r.Options.Logger == nil {
		return
	}
	r.Options.Logger.Printf(format, args...)
}

func (r *Runtime) reply(m platform.Message, text string) error {
	return r.Store.Queue(m, telegram.FormatAndSplit(text))
}

// replyAnswer queues the final agent answer, promoting Markdown images to
// native Telegram photos. Local paths resolve against the chat workspace root
// (sandbox rootfs or host workspace dir); remote https:// URLs pass through.
// Invalid images fall back to link/text with an explanation per ExtractPhotos.
func (r *Runtime) replyAnswer(m platform.Message, answer, root string) error {
	photos, cleaned, _ := telegram.ExtractPhotos(answer, root)
	var parts []string
	if len(photos) > 0 && len(strings.TrimSpace(cleaned)) == 0 {
		parts = nil
	} else {
		parts = telegram.FormatAndSplit(cleaned)
	}
	if len(photos) == 0 {
		return r.Store.Queue(m, parts)
	}
	return r.Store.QueueWithPhotos(m, parts, photos, nil)
}

// mcpStdioDial derives the mode-specific MCP stdio factory from the
// task's built-in runner: host children for host mode, the chat sandbox
// namespace for sandbox mode. Unknown runners (tests, future modes) yield
// nil, which marks stdio servers unavailable while HTTP and ordinary
// tools keep working. There is no cross-mode fallback.
func mcpStdioDial(base agent.Tools, policy *redaction.Policy) mcpclient.TransportFactory {
	switch b := base.(type) {
	case *host.Runner:
		return mcpclient.HostStdioFactory(b.Options.WorkingDir, b.Options.Environment, policy)
	case *sandbox.Runner:
		return mcpclient.SandboxStdioFactory(b.Options, b.RootFS, policy)
	default:
		return nil
	}
}

func (r *Runtime) run(ctx context.Context, m platform.Message, runID string) bool {
	stopTyping := func() {}
	if r.Sink != nil {
		stopTyping = startTyping(ctx, r.Sink, m)
	}
	defer stopTyping()
	runStart := time.Now()
	r.logf("[RUN] Task started | update=%d chat=%d topic=%d", m.UpdateID, m.ChatID, m.TopicID)
	live := newLiveReporter(r.Sink, m, r.Options.Redaction)
	// Only announce provisioning if it is slow (real first-time setup).
	// The fast path (existing chat folder, e.g. right after /models)
	// skips straight to contacting the model to avoid confusion.
	preparingTimer := time.AfterFunc(800*time.Millisecond, func() { live.SetStatus("Working\u2026 preparing workspace") })
	answer := ""
	var runErr error
	var continuationSaved bool
	var continuationSaveErr error
	root, err := r.Workspaces.Ensure(ctx, m)
	preparingTimer.Stop()
	if err != nil {
		runErr = fmt.Errorf("workspace provisioning: %w", err)
		r.logf("[RUN] Workspace preparation failed | update=%d elapsed=%s error=%q", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, runErr.Error()))
	} else {
		conversation, err := r.loadModelConversation(m)
		if err != nil {
			runErr = err
			r.logf("[RUN] Conversation loading failed | update=%d elapsed=%s error=%q", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, err.Error()))
		} else {
			r.logf("[MODEL] Model selected | update=%d model=%q", m.UpdateID, conversation.Model)
			provider, err := r.Providers(conversation)
			if err != nil {
				runErr = err
			} else {
				defer closeProvider(provider)
				if identity, ok := provider.(interface{ SessionIdentity() string }); ok {
					conversation.Identity = identity.SessionIdentity()
				}
				// Save routing identity before the first request, including empty history.
				if err = r.Store.Save(m.ConversationKey(), conversation); err != nil {
					runErr = err
					r.logf("[RUN] Provider identity saving failed | update=%d elapsed=%s error=%q", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, err.Error()))
				} else {
					options := r.Options
					options.Model = conversation.Model
					options.Thinking = conversation.Thinking
					options.MaxSteps = conversation.MaxSteps
					options.Images = m.Images
					options.NextInput = nil
					options.NextMessages = func(final bool) []llm.Message { return r.takeSteer(m.WorkspaceKey(), final) }
					options.OnSteer = live.Steered
					live.SetStatus("Working\u2026 contacting " + conversation.Model)
					toolCount := 0
					options.OnStream = func(ev llm.StreamEvent) { live.StreamEvent(ev) }
					options.OnToolStart = func(name string) {
						toolCount++
						live.ToolStart(name, toolCount)
					}
					options.OnToolEnd = func(name string, toolErr error) { live.ToolEnd(name, toolCount, toolErr) }
					baseTools := r.Tools(root)
					r.mu.Lock()
					active := r.active[m.WorkspaceKey()]
					r.mu.Unlock()
					shellTimeout := active.shellTimeout
					if shellTimeout <= 0 {
						shellTimeout = r.Config.ShellDuration()
					}
					if setter, ok := baseTools.(shellTimeoutSetter); ok {
						setter.SetShellTimeout(shellTimeout)
					}
					// Compose MCP tools with the built-in host/sandbox and
					// schedule tools for this task only: one wrapper per
					// task means concurrent chats never share MCP
					// sessions, and agent.Run's deferred CloseTask
					// releases them on completion, cancellation, timeout,
					// setup failure, or shutdown. Inactive MCP returns
					// baseTools unchanged (no setup, no sessions).
					mcpTools := mcpclient.Wrap(baseTools, r.Config, r.Options.Redaction, mcpStdioDial(baseTools, r.Options.Redaction), reservedRuntimeTools()...)
					schedules := &scheduleTools{base: mcpTools, runtime: r, owner: m}
					memory := &memoryTools{scheduleTools: schedules, interactive: runID == ""}
					uploads := &uploadTools{memoryTools: memory, root: root}
					views := &viewTools{uploadTools: uploads, provider: provider, model: options.Model, vision: llm.SupportsImageInput(provider, options.Model)}
					options.TakeToolImages = views.takeImages
					plans := &taskTools{viewTools: views}
					base := &learningTools{base: plans, runtime: r, owner: m}
					tools := &discoveryTools{learningTools: base}
					if setter, ok := interface{}(tools).(interface{ SetProcessHooks(process.Hooks) }); ok {
						interimSequence := 0
						setter.SetProcessHooks(process.Hooks{
							OnStart: active.interactive, Wake: active.wake, HumanAvailable: runID == "",
							HasInput: func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.active[m.WorkspaceKey()].pending) > 0 },
							Interim: func(text string) error {
								interimSequence++
								return r.Store.QueueTaskNotice(m, runID, interimSequence, telegram.FormatAndSplit(r.Options.Redaction.Text(redaction.Remote, text)))
							},
						})
					}
					if setter, ok := interface{}(tools).(shellHookSetter); ok {
						hookOwner := m
						hookRunID := runID
						hookTimeout := shellTimeout
						setter.SetShellTimeoutHook(func(hookCtx context.Context, command string, lastLines []string) bool {
							return r.requestShellExtend(hookCtx, hookOwner, hookRunID, hookTimeout, command, lastLines)
						}, r.Config.ShellExtends())
					}
					// A cancelled run must not leave a shell prompt parked.
					defer func() {
						r.mu.Lock()
						if p, ok := r.approvals[m.WorkspaceKey()]; ok && p.task == m.UpdateID && ctx.Err() != nil {
							r.dropApprovalLocked(m.WorkspaceKey())
						}
						if dec, ok := r.shellPrompts[m.WorkspaceKey()]; ok && dec.owner.UpdateID == m.UpdateID {
							delete(r.shellPrompts, m.WorkspaceKey())
							select {
							case dec.ch <- false:
							default:
							}
						}
						r.mu.Unlock()
					}()
					history := r.memoryHistoryWithin(m, conversation, m.Text, r.memoryContextBytes())
					history = r.instructionContext(m, history)
					result, err := agent.Run(ctx, provider, tools, history, m.Text, options)
					plans.interrupt(err)
					if summarizer, ok := mcpTools.(interface{ Summary() string }); ok {
						r.logf("[MCP] Task tools | update=%d %s", m.UpdateID, r.Options.Redaction.Text(redaction.Terminal, summarizer.Summary()))
					}
					answer = result.Answer
					if uploads.attempted || plans.blocked || plans.taskID != "" {
						answer = telegram.SkipLocalPhotos(answer)
						if strings.TrimSpace(answer) == "" && len(uploads.queued) > 0 {
							answer = "附件已排入傳送佇列。"
						}
					}
					runErr = err
					if err == nil {
						r.logf("[RUN] Agent result received | update=%d elapsed=%s steps=%d tool_calls=%d", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), result.ModelSteps, result.ToolCalls)
						conversation.Pairs = append(conversation.Pairs, state.Pair{User: m.Text, Answer: answer, Steers: result.Steers})
						sourceID := fmt.Sprintf("update:%s:%d", m.Platform, m.UpdateID)
						if runID != "" {
							sourceID = "schedule:" + runID
						}
						if r.Config.Memory.Enabled && !memory.editAttempted {
							err = r.Store.CommitExchange(m, sourceID, conversation, time.Now())
						} else {
							err = r.Store.Save(m.ConversationKey(), conversation)
						}
						if err != nil {
							runErr = fmt.Errorf("save history: %w", err)
							r.logf("[RUN] History saving failed | update=%d elapsed=%s error=%q", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, err.Error()))
						}
					} else {
						r.logf("[RUN] Agent stopped with error | update=%d elapsed=%s error=%q", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, err.Error()))
						// Explicit cancellation does not add the cancelled run to history.
						// Other failures retain bounded context, not a replayable tool queue.
						if ctx.Err() != context.Canceled {
							failure := "Task interrupted without a final answer: " + r.Options.Redaction.Text(redaction.Remote, err.Error())
							conversation.Pairs = append(conversation.Pairs, state.Pair{User: m.Text, Answer: failure, Steers: result.Steers, Progress: result.Progress, Interrupted: true})
							if saveErr := r.Store.Save(m.ConversationKey(), conversation); saveErr != nil {
								continuationSaveErr = saveErr
								r.report(fmt.Errorf("save continuation context: %w", saveErr))
							} else {
								continuationSaved = true
							}
						}
						// Journal the failure as a digestible lesson (issue #34 pit 5).
						if r.Config.Memory.Enabled && !memory.editAttempted {
							failureID := fmt.Sprintf("update:%s:%d:failed", m.Platform, m.UpdateID)
							if runID != "" {
								failureID = "schedule:" + runID + ":failed"
							}
							if ferr := r.Store.RecordFailure(m, failureID, m.Text, err.Error(), time.Now()); ferr != nil {
								r.report(fmt.Errorf("record failure memory: %w", ferr))
							}
						}
					}
				}
			}
		}
	}
	if runErr != nil {
		outcome := "failed"
		if ctx.Err() == context.Canceled {
			answer = "Task cancelled."
			outcome = "cancelled"
		} else if ctx.Err() == context.DeadlineExceeded {
			answer = "Task reached its deadline."
			outcome = "timed out"
		} else {
			answer = "Task failed: " + r.Options.Redaction.Text(redaction.Remote, runErr.Error())
		}
		r.report(runErr)
		if continuationSaved {
			answer += "\nTask context saved. Send a follow-up in this topic to continue."
		} else if continuationSaveErr != nil {
			answer += "\nWarning: task context could not be saved; please restate the original request and verify any completed actions."
		}
		if pending := r.discardSteer(m.WorkspaceKey()); pending > 0 {
			answer += fmt.Sprintf("\n%d pending follow-up message(s) were not applied; please resend them.", pending)
		}
		r.logf("[RUN] Task %s | update=%d duration=%s error=%q", outcome, m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, runErr.Error()))
	} else {
		r.logf("[RUN] Task execution completed | update=%d duration=%s", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond))
	}
	if runErr != nil {
		live.FinishError(answer)
	} else {
		live.FinishSuccess()
	}
	var replyErr error
	if runID == "" {
		replyErr = r.replyAnswer(m, answer, root)
	} else {
		status := "succeeded"
		if runErr != nil {
			status = "failed"
		}
		if ctx.Err() == context.Canceled {
			status = "interrupted"
			r.mu.Lock()
			if r.active[m.WorkspaceKey()].userCancelled {
				status = "cancelled"
			}
			r.mu.Unlock()
		}
		photos, cleaned, _ := telegram.ExtractPhotos(answer, root)
		var parts []string
		if len(photos) > 0 && len(strings.TrimSpace(cleaned)) == 0 {
			parts = nil
		} else {
			parts = telegram.FormatAndSplit(cleaned)
		}
		if len(photos) == 0 {
			replyErr = r.Store.FinishRun(runID, status, parts)
		} else {
			replyErr = r.Store.FinishRunWithPhotos(runID, status, parts, photos)
		}
	}
	if err := replyErr; err != nil {
		r.logf("[TELEGRAM] Reply queueing failed | update=%d elapsed=%s error=%q", m.UpdateID, time.Since(runStart).Truncate(time.Millisecond), r.Options.Redaction.Text(redaction.Terminal, err.Error()))
		r.report(err)
	}
	return runErr == nil && replyErr == nil
}
func (r *Runtime) Close() {
	r.mu.Lock()
	r.closed = true
	for key := range r.approvals {
		r.dropApprovalLocked(key)
	}
	r.queued = nil
	if r.scheduleCancel != nil {
		r.scheduleCancel()
	}
	if r.digestCancel != nil {
		r.digestCancel()
	}
	if r.inboxCancel != nil {
		r.inboxCancel()
	}
	if r.proactiveCancel != nil {
		r.proactiveCancel()
	}
	for _, t := range r.active {
		if t.cancel != nil {
			t.cancel()
		}
	}
	done := r.scheduleDone
	digestDone := r.digestDone
	inboxDone := r.inboxDone
	proactiveDone := r.proactiveDone
	r.mu.Unlock()
	if done != nil {
		<-done
	}
	if digestDone != nil {
		<-digestDone
	}
	if inboxDone != nil {
		<-inboxDone
	}
	if proactiveDone != nil {
		<-proactiveDone
	}
	r.wg.Wait()
}
func (r *Runtime) Wait() { r.wg.Wait() }

func reservedRuntimeTools() []string {
	reserved := []string{instructionName, currentTimeName, imageGenerateName, transcribeName, synthesizeName, httpToolName, scheduleCreateName, scheduleListName, scheduleDeleteName, schedulePauseName, scheduleResumeName, scheduleUpdateName, learningRecallName, memorySearchName, memorySaveName, memoryUpdateName, memoryDeleteName, approvalName, viewImageName, toolSearchName, toolInvokeName}
	reserved = append(reserved, learningManagementNames...)
	reserved = append(reserved, interactionNames...)
	reserved = append(reserved, taskNames...)
	reserved = append(reserved, conversationNames...)
	for _, spec := range uploadSpecs {
		reserved = append(reserved, spec.name)
	}
	return reserved
}
