package bot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/tigersoldier/pi-gateway/gwclient"
	"github.com/tigersoldier/pi-gateway/protocol"
)

// startGrace bounds how long a turn waits for evidence that the agent actually
// started. pi publishes agent_start before doing any work, so this is only
// reached when a prompt is accepted and then produces nothing.
const (
	startGrace                = 15 * time.Second
	renderTerminalTimeout     = 15 * time.Second
	renderTickTimeout         = 15 * time.Second
	assistantMessageSeparator = "\n\n"
	progressMarkerOpen        = "[[slack-progress:"
	progressMarkerClose       = "]]"
	maxProgressTitleRunes     = 80
	maxPendingProgressTitles  = 64
	maxSeenToolCallIDs        = 64
	maxToolCallIDBytes        = 256
	maxToolNameBytes          = 256
	maxProgressDetailTitles   = 6
	maxProgressDetailsRunes   = 600
	maxProgressReportTasks    = 40
	maxPendingTaskUpdates     = (maxProgressReportTasks + 2) * 2
	maxTurnErrorRunes         = 400
	turnProgressTaskID        = "turn-progress"
	progressOverflowTaskID    = "tool-step-overflow"

	// A model can end its response right after a progress marker, before the
	// tool call that marker announced. The continuation prompt explicitly waives
	// the marker, because asking for a bare continuation teaches the model to
	// answer with another marker. Retry a few times in a row without tool work so
	// a stuck model cannot loop, but allow a larger overall budget so a long
	// tool-running turn can recover from isolated stops.
	maxConsecutiveProgressMarkerRetries = 3
	maxProgressMarkerContinuations      = 20
	progressMarkerContinuationText      = "Your previous response ended after emitting a progress marker without calling a tool. Do not emit a progress marker in this response — invoke the tool directly now, or provide your final answer."
)

// boundedIDSet deduplicates a rolling window of IDs without retaining
// unbounded per-turn state. Callers serialize access with turnState.mu.
type boundedIDSet struct {
	ids   map[string]struct{}
	order []string
}

func (s *boundedIDSet) Add(id string) bool {
	if s.ids == nil {
		s.ids = make(map[string]struct{})
	}
	if _, exists := s.ids[id]; exists {
		return false
	}
	if len(s.order) == maxSeenToolCallIDs {
		delete(s.ids, s.order[0])
		copy(s.order, s.order[1:])
		s.order = s.order[:len(s.order)-1]
	}
	s.ids[id] = struct{}{}
	s.order = append(s.order, id)
	return true
}

func (s *boundedIDSet) Clear() {
	clear(s.ids)
	s.order = nil
}

func (s *boundedIDSet) Len() int { return len(s.ids) }

// slotPollInterval covers the window in which the thread's turn slot is held
// but no turn state is published yet: runTurn takes the slot before it
// publishes its reservation, and releases it after clearing the state.
const (
	slotPollInterval = 20 * time.Millisecond
	// queuePollInterval is how often a waiting prompt re-reads the running
	// turn's activity. The turn itself wakes the wait immediately when it ends;
	// this timer only decides when waiting has stopped making progress.
	queuePollInterval = 250 * time.Millisecond
	// toolTimeoutGrace lets the tool report its own timeout before a queued
	// prompt treats the turn as stuck.
	toolTimeoutGrace = 5 * time.Second
	// maxToolTimeoutSeconds bounds an explicit tool timeout so a malformed or
	// extreme argument cannot overflow a Duration or park a waiter forever.
	maxToolTimeoutSeconds = 7 * 24 * 60 * 60
)

// busyTurnError is a request that could not get its thread's turn slot within
// the admission budget. Nothing was sent to pi, so it is an answered refusal
// rather than a failed turn, and the answer names the turn blocking the thread
// and the one control that ends it.
type busyTurnError struct{ summary string }

func (e *busyTurnError) Error() string {
	detail := ""
	if e.summary != "" {
		detail = " (" + e.summary + ")"
	}
	return "the previous turn in this thread is still running" + detail +
		"; I did not start this message. `@pi /abort` stops that turn, then send it again"
}

// busyErrorFor describes the turn that is holding the thread's slot.
func busyErrorFor(active *turnState) error {
	summary := ""
	if active != nil {
		summary = active.runningSummary(time.Now())
	}
	return &busyTurnError{summary: summary}
}

// acquireSlot takes the thread's turn slot. Waiting is governed by the running
// turn's progress: a streaming model or a tool inside its own timeout keeps the
// wait alive, while a silent turn past its budget is answered instead.
func (th *thread) acquireSlot(ctx context.Context, idleWait time.Duration) error {
	for {
		if th.turnMu.TryLock() {
			return nil
		}
		if err := th.awaitSlot(ctx, idleWait); err != nil {
			return err
		}
	}
}

// awaitSlot waits once for the thread's turn slot to change hands: the running
// turn finished, the slot is between turns, or its progress budget ran out. A
// nil error means the caller should try the slot again.
func (th *thread) awaitSlot(ctx context.Context, idleWait time.Duration) error {
	active := th.cur.Load()
	if active == nil {
		// The slot is held without a published turn for the moment runTurn takes
		// to publish or tear one down, so a short poll is the whole wait.
		select {
		case <-time.After(slotPollInterval):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return th.waitForTurn(ctx, active, idleWait)
}

// waitForTurn blocks until the running turn ends or stops making progress.
// Streaming deltas and tool updates refresh the running turn's activity, and a
// tool with an explicit timeout gets that timeout (+ a small grace) instead of
// the default idle budget. Waiting on a silent turn forever is how a queued
// request disappears without a trace; past its budget it is answered instead
// of started (DESIGN.md §7).
func (th *thread) waitForTurn(ctx context.Context, active *turnState, idleWait time.Duration) error {
	ticker := time.NewTicker(queuePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-active.finishedCh:
			return nil
		default:
		}
		now := time.Now()
		if !now.Before(active.admissionDeadline(now, idleWait)) {
			// The turn may have finished between the checks above and the
			// deadline test; prefer the finish over a boundary-time refusal.
			select {
			case <-active.finishedCh:
				return nil
			default:
				return busyErrorFor(active)
			}
		}
		select {
		case <-active.finishedCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// runTurn prompts the thread's session and renders the answer.
func (th *thread) runTurn(ctx context.Context, m Message, r Renderer) error {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx = turnCtx

	pending := th.registerPending(m)
	defer th.removePending(pending)

	var st *turnState
	defer func() {
		if st != nil {
			st.discardOutbound()
		}
	}()
	held := false
	waited := false
	queuedReaction := false
	// A queued prompt waits while the running turn is making progress. The
	// budget is an inactivity budget, not a total wait: streaming output and
	// tool updates refresh it, and an explicit tool timeout replaces it.
	idleWait := th.b.queueWait()
	for {
		if !th.turnMu.TryLock() {
			waited = true
			if !queuedReaction && !th.pendingPromoted(pending) {
				th.b.queueRequest(ctx, m)
				queuedReaction = true
			}
			if err := th.awaitSlot(ctx, idleWait); err != nil {
				if th.promotionAccepted(pending) {
					return nil
				}
				return err
			}
			continue
		}
		held = true
		active := th.cur.Load()
		if active == nil {
			// A bare /steer may have promoted this request while it waited. If it
			// did, its text already went to the turn that owned the slot; do not
			// start a second turn for the same message.
			if !th.claimPending(pending) {
				th.turnMu.Unlock()
				return nil
			}
			st = newPromptTurnState()
			st.requesterUserID = m.UserID
			st.cancel = cancel
			if th.cur.CompareAndSwap(nil, st) {
				break
			}
			active = th.cur.Load()
		}
		th.turnMu.Unlock()
		held = false

		if active == nil {
			continue
		}
		waited = true
		if !queuedReaction && !th.pendingPromoted(pending) {
			th.b.queueRequest(ctx, m)
			queuedReaction = true
		}
		if err := th.waitForTurn(ctx, active, idleWait); err != nil {
			if th.promotionAccepted(pending) {
				return nil
			}
			return err
		}
	}
	defer func() {
		th.cur.CompareAndSwap(st, nil)
		st.finish()
		if held {
			th.turnMu.Unlock()
		}
	}()
	if waited {
		// startTurn raised the indicator before waiting for this lock. An
		// observed turn may have lowered it while this request was queued.
		th.b.setStatus(ctx, th, StatusBusy)
	}
	th.b.startRequest(ctx, m, queuedReaction)

	client, err := th.ensure(ctx, m.Text)
	if err != nil {
		if st.hardSessionFailure() {
			return st.turnFailure(true)
		}
		return turnSetupError(err)
	}
	sessionPath := th.snapshot().SessionPath

	// GetLastAssistantText returns the session's last answer, which is not
	// necessarily an answer to *this* prompt, so remember it and refuse to
	// present a stale answer as new.
	before, err := client.GetLastAssistantText(ctx)
	if err != nil {
		th.log.Debug("cannot read the previous answer", "error", err)
	} else {
		th.rememberAssistant(before)
	}

	stopFlush := th.flush(ctx, st, r)
	defer func() {
		_ = st.waitAbortResolution(context.Background())
		st.finishOpenTasks()
		stopFlush()
	}()

	// What the thread has been saying since the last turn rides in front of this
	// request (DESIGN.md §4). The fetch happens here — after the session exists
	// and before the prompt — because the prompt is the only place a transcript
	// can go. The reply remains lazy until the agent produces visible text.
	obs := th.observe(ctx, m)
	prepared, err := th.preparePrompt(ctx, m, obs)
	if err != nil {
		return err
	}
	if len(prepared.warnings) > 0 {
		th.b.reply(ctx, Notice{Thread: &m.Thread, UserID: m.UserID,
			Text: "Some attachments could not be read:\n" + strings.Join(prepared.warnings, "\n")})
	}

	// The instruction that explains the transcript travels once per session:
	// the one we create carries it in its system prompt, and one we adopted gets
	// it in front of the first prompt of the conversation (DESIGN.md §4).
	instruction := th.neededInstruction(ctx)

	if st.hardSessionFailure() {
		th.close(ctx)
		return st.turnFailure(true)
	}

	// A live agent_start during preparation temporarily replaces this prompt
	// reservation. Yield the lock so its observed reply can render first, then
	// restore this reservation before sending the prompt.
	for {
		st.renderable.Store(true)
		active := th.cur.Load()
		if active == nil {
			if th.cur.CompareAndSwap(nil, st) {
				break
			}
			continue
		}
		if active == st {
			break
		}
		st.renderable.Store(false)
		waited = true
		held = false
		th.turnMu.Unlock()
		if err := th.waitForTurn(ctx, active, idleWait); err != nil {
			return err
		}
		if err := th.acquireSlot(ctx, idleWait); err != nil {
			return err
		}
		held = true
		if err := ctx.Err(); err != nil {
			return err
		}
		th.b.setStatus(ctx, th, StatusBusy)
		client, err = th.ensure(ctx, m.Text)
		if err != nil {
			if st.hardSessionFailure() {
				return st.turnFailure(true)
			}
			return turnSetupError(err)
		}
		if latest, readErr := client.GetLastAssistantText(ctx); readErr == nil {
			before = latest
			th.rememberAssistant(before)
		}
	}
	prompt := prepared.text
	if instruction != "" {
		prompt = instruction + "\n\n" + prompt
	}
	consecutiveRetries := 0
	totalRetries := 0
	for attempt := 0; ; attempt++ {
		if attempt == 0 {
			if _, err := client.Prompt(ctx, trimPrompt(prompt), prepared.images...); err != nil {
				if st.sessionDeleted() {
					th.forgetSessionForPath(ctx, sessionPath)
					return publicError("this session was deleted outside pi-chat; the next message starts a new one", err)
				}
				return publicError("I couldn't send the request to the agent", err)
			}
			// The prompt is where those messages went, so this is the first moment the
			// watermark may move past them — and the instruction is owed until a prompt
			// has actually carried it.
			th.rememberObserved(ctx, obs)
			if instruction != "" {
				th.instructionSent()
			}
		} else {
			if _, err := client.Prompt(ctx, progressMarkerContinuationText); err != nil {
				if st.sessionDeleted() {
					th.forgetSessionForPath(ctx, sessionPath)
					return publicError("this session was deleted outside pi-chat; the next message starts a new one", err)
				}
				return publicError("I couldn't continue the request to the agent", err)
			}
		}
		if err := st.waitStarted(ctx, startGrace); err != nil {
			if failure := st.abortFailure(); failure != nil {
				return failure
			}
			if errors.Is(err, context.Canceled) {
				return publicError("the turn was canceled", err)
			}
			return err
		}
		if err := awaitSettledOrDone(ctx, client, st); err != nil {
			if st.sessionDeleted() {
				th.forgetSessionForPath(ctx, sessionPath)
				return publicError("this session was deleted outside pi-chat; the next message starts a new one", err)
			}
			if failure := st.abortFailure(); failure != nil {
				return failure
			}
			if errors.Is(err, context.Canceled) {
				return publicError("the turn was canceled", err)
			}
			return publicError("the gateway connection was lost while the agent was working", err)
		}
		// A concurrent `/abort` can race with settlement. Wait for its gateway
		// outcome before finalizing the Slack task or stopping the renderer.
		if err := st.waitAbortResolution(context.Background()); err != nil {
			return publicError("the stop request could not be completed", err)
		}

		// The turn is over, wherever it ended: remember how far this connection
		// got, so reopening the thread resumes here instead of replaying it. A
		// deleted session has nothing left to resume, so it is handled first.
		if st.sessionDeleted() {
			th.forgetSessionForPath(ctx, sessionPath)
			return publicError("this session was deleted outside pi-chat; the next message starts a new one", errSessionGone)
		}
		if st.hardSessionFailure() {
			th.close(ctx)
			return st.turnFailure(true)
		}
		th.saveCursorAfterActivity(ctx, client)

		final, readErr := client.GetLastAssistantText(ctx)
		if readErr != nil {
			th.log.Warn("cannot read the answer", "error", readErr)
		}
		// GetLastAssistantText returns just the last assistant message. Preserve
		// earlier visible messages and fall back to streamed text if reading back
		// failed, while letting the authoritative final text correct the last one.
		rawFinal := final
		final = st.authoritativeText(final)
		if readErr != nil && final == "" {
			st.recordReadError(readErr)
		}
		if final != "" {
			th.rememberAssistant(final)
		}
		// Some models end a response right after a progress marker and before
		// the tool call it announced. That is a premature stop, not an answer:
		// resume the same user turn with a brief continuation. Tool work resets
		// the consecutive budget; the total budget still bounds a stuck model.
		if final == "" && readErr == nil && onlyProgressMarkers(rawFinal) &&
			st.canContinueAfterProgressMarker() {
			if st.sawToolExecution() {
				consecutiveRetries = 0
			}
			if consecutiveRetries < maxConsecutiveProgressMarkerRetries &&
				totalRetries < maxProgressMarkerContinuations {
				consecutiveRetries++
				totalRetries++
				th.log.Warn("the agent stopped after a progress marker without a tool call; continuing",
					"thread", th.key, "session", sessionPath,
					"retry", consecutiveRetries, "max_retries", maxConsecutiveProgressMarkerRetries,
					"continuation", totalRetries, "max_continuations", maxProgressMarkerContinuations)
				// agent_settled closes the local done signal, but the gateway's own
				// settled frame may still be in flight. AwaitSettled covers the gateway
				// latch; GetState is a round-trip barrier that guarantees the read loop
				// has fed every earlier frame into this reservation before it is reused.
				settleCtx, cancelSettle := context.WithTimeout(ctx, gatewayTimeout)
				settleErr := client.AwaitSettled(settleCtx)
				if settleErr == nil {
					_, settleErr = client.GetState(settleCtx)
				}
				cancelSettle()
				if settleErr != nil {
					if errors.Is(settleErr, context.DeadlineExceeded) {
						// Without a confirmed settlement the continuation could race the
						// previous turn's frame. Keep the original failure rather than hang.
						th.log.Warn("the gateway did not confirm the previous response settled; not continuing",
							"thread", th.key, "session", sessionPath, "error", settleErr)
						return errors.New("the agent produced no answer")
					}
					if st.sessionDeleted() {
						th.forgetSessionForPath(ctx, sessionPath)
						return publicError("this session was deleted outside pi-chat; the next message starts a new one", settleErr)
					}
					if isGone(settleErr) {
						th.forgetSessionForPath(ctx, sessionPath)
						return publicError("this session was deleted outside pi-chat; the next message starts a new one", settleErr)
					}
					if failure := st.abortFailure(); failure != nil {
						return failure
					}
					if errors.Is(settleErr, context.Canceled) {
						return publicError("the turn was canceled", settleErr)
					}
					return publicError("the gateway connection was lost while the agent was working", settleErr)
				}
				before = rawFinal
				stopFlush()
				st.rearmForContinuation()
				stopFlush = th.flush(ctx, st, r)
				continue
			}
			th.log.Warn("the progress-marker continuation budget is exhausted; not continuing",
				"thread", th.key, "session", sessionPath,
				"consecutive_retries", consecutiveRetries,
				"max_consecutive_retries", maxConsecutiveProgressMarkerRetries,
				"continuations", totalRetries,
				"max_continuations", maxProgressMarkerContinuations)
		}
		if failure := st.turnFailure(final != ""); failure != nil {
			return failure
		}
		if final == "" && len(st.stagedOutboundFiles()) == 0 {
			return errors.New("the agent produced no answer")
		}
		if final != "" && final == before && !st.sawWork() {
			return errors.New("the agent produced no answer")
		}

		st.finishOpenTasks()
		stopFlush()
		if err := r.Finish(ctx, final); err != nil {
			return publicError("the answer was produced, but the chat message could not be updated", err)
		}
		filesOK := th.finishOutboundFiles(ctx, st, final)
		th.clearProgress(ctx)
		th.touch()
		if filesOK {
			th.b.completeRequest(ctx, m)
		} else {
			th.b.failRequest(ctx, m)
		}
		return nil
	}
}

// awaitSettledOrDone waits for pi to settle, but also stops when the turn has
// already observed a terminal session state. A crashed or stopped session does
// not produce gw_turn settled, and waiting only on the gateway latch would hold
// the thread until shutdown.
func awaitSettledOrDone(ctx context.Context, client *gwclient.Client, st *turnState) error {
	settled := make(chan error, 1)
	go func() {
		settled <- client.AwaitSettled(ctx)
	}()
	select {
	case err := <-settled:
		return err
	case <-st.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// renderObservedTurn renders a turn the session started without a Slack
// prompt. It waits for visible text or task progress before creating a Slack
// reply, so synthetic wakes never become empty Slack replies.
func (th *thread) renderObservedTurn(st *turnState, client *gwclient.Client) {
	th.turnMu.Lock()
	defer th.finishTurn(st)
	defer st.discardOutbound()
	sessionPath := th.snapshot().SessionPath
	defer func() {
		if st.sessionDeleted() {
			th.forgetSessionForPath(context.Background(), sessionPath)
		}
	}()

	ctx := th.b.lifetime
	if ctx == nil || ctx.Err() != nil {
		return
	}
	th.touch()
	th.b.setStatus(ctx, th, StatusBusy)
	stopStatusRefresh := th.b.startStatusKeepalive(ctx, th)
	defer func() {
		stopStatusRefresh()
		th.b.setStatus(context.WithoutCancel(ctx), th, StatusIdle)
	}()

	if client == nil {
		client = th.live()
	}
	before, haveBefore := th.assistantBaseline()
	if client != nil && !haveBefore {
		text, err := client.GetLastAssistantText(ctx)
		haveBefore = err == nil
		if err != nil {
			th.log.Debug("cannot read the previous answer before an asynchronous turn", "error", err)
		} else {
			before = sha256.Sum256([]byte(text))
			th.rememberAssistant(text)
		}
	}
	var disconnected <-chan struct{}
	setClient := func(c *gwclient.Client) {
		client = c
		if c == nil {
			disconnected = nil
			return
		}
		disconnected = c.Done()
	}
	setClient(client)
	reconnect := func() error {
		c, err := th.reconnectObservedTurn(ctx, st, before, haveBefore)
		if err == nil {
			setClient(c)
		}
		return err
	}
	reconcile := func() {
		if client == nil || st.sessionDeleted() || th.cur.Load() != st {
			return
		}
		final, err := client.GetLastAssistantText(ctx)
		if err != nil {
			th.log.Debug("cannot reconcile the completed asynchronous answer", "error", err)
			return
		}
		if reconcileObservedText(st, final, before, haveBefore) {
			th.rememberAssistant(final)
		}
	}
	isDone := func() bool {
		select {
		case <-st.doneCh:
			return true
		default:
			return false
		}
	}

	// A native completion can wake the parent without it producing a reply.
	// Don't create an empty placeholder unless task progress is available.
	for st.text() == "" && !st.hasPendingTaskUpdates() {
		select {
		case <-st.textCh:
		case <-st.taskCh:
		case <-st.doneCh:
			if st.text() == "" && !st.hasPendingTaskUpdates() {
				reconcile()
				if st.text() == "" && !st.hasPendingTaskUpdates() {
					if failure := st.terminalFailure(false); failure != nil {
						th.log.Warn("asynchronous turn failed", "thread", th.key, "error", failure)
						noticeCtx, noticeCancel := context.WithTimeout(context.WithoutCancel(ctx), renderTerminalTimeout)
						th.b.reply(noticeCtx, Notice{Thread: &th.t, Text: ":warning: pi-chat: " + PublicMessage(failure)})
						noticeCancel()
					}
					if st.hardSessionFailure() {
						if !st.sessionDeleted() {
							th.close(ctx)
						}
					} else if client != nil && !st.sessionDeleted() {
						th.saveCursorAfterActivity(ctx, client)
					}
					return
				}
			}
		case <-disconnected:
			if err := reconnect(); err != nil {
				if isDone() {
					reconcile()
					if st.text() != "" || st.hasPendingTaskUpdates() {
						continue
					}
				}
				th.log.Warn("cannot reconnect before an asynchronous reply", "error", err)
				return
			}
		case <-ctx.Done():
			return
		}
	}

	m := Message{Thread: th.t, Workspace: th.t.Workspace}
	r, err := th.b.plat.StartTurn(ctx, m)
	if err != nil {
		th.log.Error("cannot start the asynchronous reply", "error", err)
		noticeCtx, noticeCancel := context.WithTimeout(context.WithoutCancel(ctx), renderTerminalTimeout)
		th.b.reply(noticeCtx, Notice{Thread: &th.t, Text: ":warning: pi-chat: " + PublicMessage(publicError("I couldn't start the reply", err))})
		noticeCancel()
		return
	}
	stopFlush := th.flush(ctx, st, r)
	defer func() {
		_ = st.waitAbortResolution(context.Background())
		st.finishOpenTasks()
		stopFlush()
	}()
	if st.hasPendingTaskUpdates() {
		st.signalTaskUpdate()
	}

	var waitErr error
waitForCompletion:
	for !isDone() {
		select {
		case <-st.doneCh:
		case <-disconnected:
			if err := reconnect(); err != nil {
				if !isDone() {
					waitErr = err
				}
				break waitForCompletion
			}
		case <-ctx.Done():
			if !isDone() {
				waitErr = ctx.Err()
			}
			break waitForCompletion
		}
	}
	if st.sessionDeleted() && waitErr == nil {
		waitErr = fmt.Errorf("%w: it was deleted outside pi-chat, so the next message starts a new one", errSessionGone)
	}
	_ = st.waitAbortResolution(context.Background())
	st.finishOpenTasks()
	stopFlush()
	if waitErr == nil {
		if st.hardSessionFailure() {
			waitErr = st.turnFailure(st.text() != "")
		} else {
			reconcile()
			if failure := st.terminalFailure(st.text() != ""); failure != nil {
				waitErr = failure
			}
		}
	}
	if st.hardSessionFailure() && !st.sessionDeleted() {
		th.close(ctx)
	}

	terminalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renderTerminalTimeout)
	defer cancel()
	delivered := false
	if waitErr != nil {
		th.log.Warn("asynchronous turn failed", "thread", th.key, "error", waitErr)
		if err := r.Fail(terminalCtx, waitErr); err != nil {
			th.log.Error("cannot report the asynchronous reply failure", "error", err)
			fallbackCtx, fallbackCancel := context.WithTimeout(context.WithoutCancel(ctx), renderTerminalTimeout)
			th.b.reply(fallbackCtx, Notice{Thread: &th.t, Text: ":warning: pi-chat: " + PublicMessage(waitErr)})
			fallbackCancel()
		} else {
			delivered = true
		}
	} else {
		final := st.lastMessageText()
		if final != "" {
			th.rememberAssistant(final)
		}
		if err := r.Finish(terminalCtx, final); err != nil {
			th.log.Error("cannot finish the asynchronous reply", "error", err)
			if failErr := r.Fail(terminalCtx, publicError("the answer was produced, but the chat message could not be updated", err)); failErr != nil {
				th.log.Error("cannot report the asynchronous reply failure", "error", failErr)
			} else {
				delivered = true
			}
		} else {
			th.finishOutboundFiles(terminalCtx, st, final)
			delivered = true
		}
	}
	if delivered {
		th.clearProgress(terminalCtx)
	}
	if waitErr == nil && client != nil && !st.sessionDeleted() {
		th.saveCursorAfterActivity(ctx, client)
	}
	th.touch()
}

// reconnectObservedTurn reattaches after a connection drop while an observed
// turn is still reserved. GetState restores the gateway's running/settled bit;
// if the turn finished in the gap, the last assistant text recovers its answer.
func (th *thread) reconnectObservedTurn(ctx context.Context, st *turnState, before [32]byte, haveBefore bool) (*gwclient.Client, error) {
	backoff := 250 * time.Millisecond
	firstAttempt := true
	for {
		row := th.snapshot()
		if row.SessionPath == "" || st.sessionDeleted() {
			return nil, fmt.Errorf("%w: the thread no longer owns the observed session", errSessionGone)
		}
		client, err := th.ensure(ctx, "")
		if err == nil {
			_, err = client.GetState(ctx)
		}
		if err == nil && th.cur.Load() != st {
			return client, nil
		}
		if err == nil && !client.TurnRunning() {
			final, readErr := client.GetLastAssistantText(ctx)
			if readErr != nil {
				err = fmt.Errorf("read the asynchronous answer after reconnect: %w", readErr)
			} else {
				if th.cur.Load() != st {
					return client, nil
				}
				reconciled := reconcileObservedText(st, final, before, haveBefore)
				if !reconciled {
					page, entriesErr := client.GetEntries(ctx, row.LeafID)
					if entriesErr != nil {
						th.log.Debug("cannot inspect assistant entries after reconnect", "error", entriesErr)
					} else if row.LeafID != "" {
						reconciled = reconcileObservedEntries(
							st, final, row.LeafID, page.LeafID, page.Entries)
					} else if recovered, ok := latestAssistantTextAfter(
						page.Entries, row.LastActive.Add(time.Second)); ok {
						if final == "" {
							final = recovered
						}
						st.replace(final)
						reconciled = true
					}
				}
				if reconciled {
					if final == "" {
						final = st.lastMessageText()
					}
					th.rememberAssistant(final)
				}
				st.markDone()
				return client, nil
			}
		}
		if err == nil {
			return client, nil
		}
		if errors.Is(err, errSessionGone) || ctx.Err() != nil {
			return nil, err
		}
		if firstAttempt {
			th.log.Warn("gateway disconnected during an asynchronous turn; reconnecting", "error", err)
			firstAttempt = false
		} else {
			th.log.Debug("asynchronous turn reconnect is still failing", "error", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		backoff = min(backoff*2, 5*time.Second)
	}
}

// reconcileObservedText replaces missing or partial streamed deltas with the
// authoritative final answer, while leaving textless wakes empty.
func reconcileObservedText(st *turnState, final string, before [32]byte, haveBefore bool) bool {
	if final == "" {
		return false
	}
	current := st.text()
	if current == "" && (!haveBefore || sha256.Sum256([]byte(final)) == before) {
		return false
	}
	st.replace(final)
	return true
}

// turnState accumulates what the gateway reports about one turn.
//
// It is written by the connection's OnEvent callback, which runs on the read
// goroutine and therefore must not block or call back into the gateway
// (DESIGN.md §4). It performs in-memory parsing and bookkeeping, buffer appends,
// and non-blocking channel signals; the rendering side reads from other goroutines.
type turnState struct {
	cancel                 context.CancelFunc
	mu                     sync.Mutex
	pending                strings.Builder // text not yet rendered
	pendingEnds            []int           // offsets after a tool-call message
	pendingTasks           []TaskProgress  // task updates not yet rendered
	activeTasks            map[string]TaskProgress
	progressStartsSent     map[string]bool
	progressTaskOrder      []string
	progressStepByKey      map[string]string
	progressStepBase       map[string]string
	progressStepTimeout    map[string]time.Duration
	progressStepCounts     map[string]int
	progressStepActive     map[string]int
	progressStepErrored    map[string]bool
	progressHiddenActions  int
	progressFallbackLogged bool
	toolTaskByCallID       map[string]string
	runningTool            string // safe title of the open tool call, if any
	runningToolCall        string // the call runningTool belongs to
	runningToolTimeout     time.Duration
	lastActivity           time.Time
	toolDeadlines          map[string]time.Time
	seenToolCalls          boundedIDSet
	seenToolEnds           boundedIDSet
	executedTool           bool // a tool ran in this response; survives markDone, reset by rearm
	lastEventSeq           uint64
	progressPlanStarted    bool
	terminal               bool
	eventDone              bool // terminal event observed, independent of renderer release
	settled                bool
	progressFinalized      bool
	pendingTerminalStatus  TaskProgressStatus
	abortPending           int
	donePending            bool
	aborted                bool

	progressActionTitles         []string
	progressActionCount          int
	progressCompletedActionCount int
	progressStartedAt            time.Time
	progressElapsed              time.Duration
	progressElapsedCaptured      bool

	// rawMessage holds text since the start of the current assistant message
	// until it is known whether the message is a marker-only message or starts
	// with leading markers. Leading markers are metadata even when prose
	// follows; a marker quoted between sentences stays visible.
	rawMessage     strings.Builder
	messageDecided bool
	segmentSealed  bool
	// messageTail is the part of a decided message that could still be a
	// trailing progress marker. It is held back from the renderer until the
	// marker is completed or the message ends, so a marker on its own line at
	// the end never flashes in the reply.
	messageTail     string
	pendingProgress []string

	outcome turnOutcome

	messages       []string        // completed assistant messages with visible text
	messageOpen    bool            // a message_start has begun the current message
	currentMessage strings.Builder // visible text in the current assistant message
	shown          strings.Builder // text already handed to a renderer
	work           bool
	started        bool // a turn event established that work belongs to this reservation
	// promptReservation distinguishes a queued Slack prompt from an unsolicited
	// turn so an early agent_start can be reserved and rendered separately.
	promptReservation bool
	requesterUserID   string // Slack user who started this prompt; empty for observed turns.

	// Steering state, guarded by mu. pendingSteers are texts pi reported queued:
	// they are the only ones an abort can destroy before the model reads them.
	steerCount    int
	bareSteer     bool
	pendingSteers []steerDelivery
	lastSteering  []string

	// Outbound files staged by chat_send_file during this turn. outboundDir is
	// created lazily and removed with the turn; upload happens only after the
	// final answer is delivered.
	outboundMu      sync.Mutex
	outboundFiles   []OutboundFile
	outboundSources []string
	outboundDir     string
	outboundClosed  bool

	// firstTextCh wakes the renderer as soon as user-visible text arrives, so
	// it can create a reply without showing an empty message during thinking.
	firstTextCh   chan struct{}
	firstTextOnce sync.Once

	// renderable marks the point where this reservation may accept session
	// output. A live agent_start can claim it during prompt preparation; other
	// pre-start frames are not safely attributable to this reply.
	renderable atomic.Bool
	// deleted records that the session was deleted under this turn.
	deleted atomic.Bool

	workOnce        sync.Once
	doneOnce        sync.Once
	textOnce        sync.Once
	finishOnce      sync.Once
	workCh          chan struct{} // closed on the first sign of a running turn
	doneCh          chan struct{} // renderer wait; may close after abort resolution
	textCh          chan struct{} // closed on the first assistant text delta
	finishedCh      chan struct{} // closed after this turn's renderer is finished
	taskCh          chan struct{} // wakes the renderer when a task update arrives
	abortResolvedCh chan struct{} // wakes turn cleanup after abort RPCs resolve
}

func newTurnState() *turnState {
	return &turnState{
		activeTasks:         make(map[string]TaskProgress),
		progressStepByKey:   make(map[string]string),
		progressStepBase:    make(map[string]string),
		progressStepTimeout: make(map[string]time.Duration),
		progressStepCounts:  make(map[string]int),
		progressStepActive:  make(map[string]int),
		progressStepErrored: make(map[string]bool),
		toolDeadlines:       make(map[string]time.Time),
		lastActivity:        time.Now(),
		firstTextCh:         make(chan struct{}),
		workCh:              make(chan struct{}),
		doneCh:              make(chan struct{}),
		textCh:              make(chan struct{}),
		finishedCh:          make(chan struct{}),
		taskCh:              make(chan struct{}, 1),
		abortResolvedCh:     make(chan struct{}, 1),
	}
}

// rearmForContinuation prepares this reservation for another model response
// after a clean settlement produced no visible answer. Text already shown and
// the reply's progress history stay; only the per-response lifecycle, channels
// and terminal outcome are reset. The caller must have stopped the current
// flush loop first, because it reads these channels.
func (s *turnState) rearmForContinuation() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pending.Reset()
	s.pendingTasks = nil
	// activeTasks and the plan rows span the user turn: a continuation keeps the
	// progress already published, and its tool events add to the same report.
	s.runningTool = ""
	s.runningToolCall = ""
	s.runningToolTimeout = 0
	s.lastActivity = time.Now()
	s.seenToolCalls.Clear()
	s.seenToolEnds.Clear()
	s.executedTool = false
	s.terminal = false
	s.eventDone = false
	s.settled = false
	s.progressFinalized = false
	s.pendingTerminalStatus = ""
	s.abortPending = 0
	s.donePending = false
	s.aborted = false
	s.progressElapsedCaptured = false
	s.rawMessage.Reset()
	s.messageDecided = false
	s.messageTail = ""
	s.segmentSealed = false
	s.messageOpen = false
	s.pendingEnds = nil
	s.pendingProgress = nil
	s.currentMessage.Reset()
	s.work = false
	s.started = false
	s.outcome = turnOutcome{}

	s.workOnce = sync.Once{}
	s.doneOnce = sync.Once{}
	s.textOnce = sync.Once{}
	s.firstTextOnce = sync.Once{}
	s.workCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	s.textCh = make(chan struct{})
	s.firstTextCh = make(chan struct{})
	s.taskCh = make(chan struct{}, 1)
	s.abortResolvedCh = make(chan struct{}, 1)
}

// sawToolExecution reports whether the response that just settled executed a
// tool call. markDone clears the per-call ID sets, so the continuation budget
// needs a flag that survives settlement and is reset when rearmForContinuation
// prepares the next response.
func (s *turnState) sawToolExecution() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executedTool
}

// canContinueAfterProgressMarker reports whether a settlement that produced no
// visible answer is only a premature stop. Any user stop, hard session failure,
// read error or other terminal error must still reach the user.
func (s *turnState) canContinueAfterProgressMarker() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.eventDone {
		return false
	}
	if s.aborted || s.outcome.aborted || s.outcome.hardSessionFailure() {
		return false
	}
	if s.outcome.retryError != "" || s.outcome.compactionError != "" ||
		s.outcome.extensionError != "" || s.outcome.gatewayError != "" ||
		s.outcome.readError != "" || s.outcome.errorMessage != "" {
		return false
	}
	switch s.outcome.stopReason {
	case "", "stop":
		return true
	}
	return false
}

// feed records one gateway event. Unknown event types are ignored on purpose:
// the gateway forwards everything pi emits, and this build renders text.
func (s *turnState) hasSeenEvent(seq uint64) bool {
	if seq == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return seq <= s.lastEventSeq
}

// resetProgressTrackingLocked drops progress derived from events before a
// snapshot. The replay sequence has moved, so only newly observed tool steps
// are safe to count or publish. Callers hold s.mu.
func (s *turnState) resetProgressTrackingLocked() {
	s.pendingTasks = nil
	clear(s.activeTasks)
	s.progressStartsSent = nil
	s.progressTaskOrder = nil
	clear(s.progressStepByKey)
	clear(s.progressStepBase)
	clear(s.progressStepTimeout)
	clear(s.progressStepCounts)
	clear(s.progressStepActive)
	clear(s.progressStepErrored)
	clear(s.toolDeadlines)
	s.lastActivity = time.Now()
	s.progressHiddenActions = 0
	s.progressFallbackLogged = false
	s.toolTaskByCallID = nil
	s.seenToolCalls.Clear()
	s.seenToolEnds.Clear()
	s.progressPlanStarted = false
	s.progressActionTitles = nil
	s.progressActionCount = 0
	s.progressCompletedActionCount = 0
	s.pendingProgress = nil
}

func (s *turnState) feed(ev gwclient.Event, log *slog.Logger) bool {
	if ev.Type == "gw_snapshot" {
		if snapshot, err := ev.Snapshot(); err == nil {
			s.mu.Lock()
			s.lastEventSeq = snapshot.HeadSeq
			s.resetProgressTrackingLocked()
			s.mu.Unlock()
		}
		return true
	}
	// Resume replay carries the original sequence; never apply a frame twice.
	if ev.Seq != 0 {
		s.mu.Lock()
		if ev.Seq <= s.lastEventSeq {
			s.mu.Unlock()
			return false
		}
		s.lastEventSeq = ev.Seq
		s.mu.Unlock()
	}

	switch ev.Type {
	case "message_update", "message_start", "message_end",
		"tool_execution_start", "tool_execution_update", "tool_execution_end",
		"turn_start", "agent_start", "agent_end", "queue_update",
		"auto_retry_start", "auto_retry_end", "compaction_end":
		s.noteActivity()
	}

	switch ev.Type {
	case "message_update":
		// Streaming updates are delta-only on the wire: the assistant's text
		// arrives as text_delta fragments, and thinking and tool-call
		// arguments use the same shape with a different type (pi docs/json.md).
		var update struct {
			AssistantMessageEvent struct {
				Type  string `json:"type"`
				Delta string `json:"delta"`
			} `json:"assistantMessageEvent"`
		}
		if err := ev.Unmarshal(&update); err == nil && update.AssistantMessageEvent.Type == "text_delta" {
			s.appendAssistantDelta(update.AssistantMessageEvent.Delta)
		}
		s.markWork()

	case "message_start":
		s.startMessage()
		s.markWork()

	case "message_end":
		// message_end carries the authoritative final message, including the
		// stopReason and errorMessage of an assistant message that failed.
		s.finishMessageText()
		stopReason, assistant := s.recordAssistantEnd(ev)
		s.sealMessageSegment(stopReason, assistant)

	case "queue_update":
		// pi reports the complete steering queue whenever it changes. A text
		// that leaves it without an abort is the one the agent loop consumed.
		var queue struct {
			Steering []string `json:"steering"`
		}
		if err := ev.Unmarshal(&queue); err == nil {
			s.recordSteeringQueue(queue.Steering)
		}

	case "agent_end":
		// The fallback for a reconnect or replay that lost message_end frames.
		s.recordAgentEnd(ev)

	case "turn_start", "agent_start":
		s.markProgressStarted()
		s.markWork()

	case "tool_execution_update":
		s.markWork()

	case "tool_execution_start":
		s.recordToolTask(ev, log)
		s.markWork()

	case "tool_execution_end":
		s.recordToolCompletion(ev)
		s.markWork()

	case "agent_settled":
		// The only reliable end of work. message_end ends one message and
		// turn_end ends one turn of the agent loop: a single prompt can produce
		// several of each (a tool call, then the answer), so treating either as
		// the end would stop rendering while text was still to come. The
		// documented signal is agent_settled, or gw_turn going settled.
		s.recordAgentSettled(ev)
		s.markDone()

	case "auto_retry_start":
		s.recordAutoRetryStart(ev)

	case "auto_retry_end":
		s.recordAutoRetryEnd(ev)

	case "compaction_end":
		s.recordCompactionEnd(ev)

	case "gw_turn":
		turn, err := ev.Turn()
		if err != nil {
			return true
		}
		if turn.State == "running" {
			s.markWork()
		} else {
			s.markDone()
		}

	case "gw_session_state":
		s.recordSessionState(ev)
		state, err := ev.SessionState()
		if err == nil {
			if state.State == protocol.SessionStateDeleted {
				// The session file is gone: the thread has to stop pointing at it
				// (DESIGN.md §4, invariant 3). The flag is read by the turn path,
				// because the read goroutine must not write to the database.
				s.deleted.Store(true)
				s.finishProgressTask(TaskError)
				s.markDone()
			} else if sessionStateEndsTurn(state.State) {
				// A crash never publishes gw_turn settled; a stop may publish it
				// only after the client stopped waiting. End the local turn now
				// so runTurn can report the session failure instead of hanging.
				s.markDone()
			}
		}

	case "gw_error":
		s.recordGatewayError(ev)

	case "extension_ui_request":
		// Two kinds of frame share this type, and only one of them needs
		// answering (DESIGN.md §6).
		request, ok := ev.UIRequest()
		if !ok {
			log.Warn("pi sent an extension UI request that could not be decoded",
				"event", string(ev.Raw))
			return true
		}
		if !request.Blocking {
			// Fire-and-forget: never answered, and not silenced by `--approve`,
			// so pi-lens and friends emit these on every turn. This build has
			// nowhere to show them; phase 3 maps setStatus/setTitle onto Slack.
			if request.Method == gwclient.UIMethodNotify && request.NotifyTypeOrInfo() != "info" {
				log.Warn("pi raised a notification",
					"type", request.NotifyTypeOrInfo(), "text", stripANSI(request.Text))
				return true
			}
			return true
		}
		// The owner presents blocking dialogs outside the gateway reader and
		// routes the eventual answer back to this session.
		log.Debug("pi is waiting for a dialog response", "method", request.Method, "id", request.ID)

	case "extension_error":
		s.recordExtensionError(ev)
		log.Warn("pi reported an extension error", "event", string(ev.Raw))
	}
	return true
}

func (s *turnState) recordToolTask(ev gwclient.Event, log *slog.Logger) {
	s.finishMessageText()
	var tool struct {
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Args       json.RawMessage `json:"args"`
	}
	if err := ev.Unmarshal(&tool); err != nil {
		return
	}
	if len(tool.ToolCallID) > maxToolCallIDBytes || len(tool.ToolName) > maxToolNameBytes {
		return
	}
	callID := strings.TrimSpace(tool.ToolCallID)
	name := strings.TrimSpace(stripANSI(tool.ToolName))
	if callID == "" || name == "" {
		return
	}

	s.mu.Lock()
	if s.terminal {
		s.mu.Unlock()
		return
	}
	s.setProgressStartedAtLocked(time.Now())
	if !s.seenToolCalls.Add(callID) {
		s.mu.Unlock()
		return
	}
	s.executedTool = true
	title := safeToolTitle(name)
	usedMarker := len(s.pendingProgress) > 0
	if usedMarker {
		title = s.pendingProgress[0]
		copy(s.pendingProgress, s.pendingProgress[1:])
		s.pendingProgress[len(s.pendingProgress)-1] = ""
		s.pendingProgress = s.pendingProgress[:len(s.pendingProgress)-1]
		if title == "" {
			title = safeToolTitle(name)
		}
	}
	if containsCredentialLikeText(title) {
		title = "Using a tool"
	}
	timeout := toolTimeout(tool.Args)
	now := time.Now()
	s.lastActivity = now
	if timeout > 0 {
		s.toolDeadlines[callID] = now.Add(timeout)
	}
	s.runningTool, s.runningToolCall = title, callID
	s.runningToolTimeout = timeout
	s.rememberProgressTitleLocked(title)

	// A repeated safe title is the same observed step, not a new one: keep one
	// row, count the calls, and show the count so a long loop of one tool cannot
	// fill the plan with identical rows (DESIGN.md §6). A tool with a different
	// explicit timeout is a different row because the card shows that timeout.
	stepKey := progressStepKey(title, timeout)
	stepID := s.progressStepByKey[stepKey]
	stepTitle := title
	if stepID != "" {
		s.progressStepCounts[stepID]++
		s.progressStepActive[stepID]++
		base := s.progressStepBase[stepID]
		if base == "" {
			base = title
		}
		timeout = s.progressStepTimeout[stepID]
		stepTitle = progressStepTitle(base, s.progressStepCounts[stepID], timeout)
	} else if len(s.progressTaskOrder) < maxProgressReportTasks {
		stepID = fmt.Sprintf("tool-step-%d", len(s.progressTaskOrder)+1)
		s.progressTaskOrder = append(s.progressTaskOrder, stepID)
		s.progressStepByKey[stepKey] = stepID
		s.progressStepBase[stepID] = title
		s.progressStepTimeout[stepID] = timeout
		s.progressStepCounts[stepID] = 1
		s.progressStepActive[stepID] = 1
		stepTitle = progressStepTitle(title, 1, timeout)
	} else {
		stepID = progressOverflowTaskID
		s.progressHiddenActions++
		s.progressStepActive[stepID]++
		stepTitle = fmt.Sprintf("Additional actions (%d)", s.progressHiddenActions)
	}
	step := TaskProgress{ID: stepID, Title: stepTitle, Status: TaskInProgress}
	s.activeTasks[stepID] = step
	if s.toolTaskByCallID == nil {
		s.toolTaskByCallID = make(map[string]string)
	}
	if len(s.toolTaskByCallID) < maxSeenToolCallIDs {
		s.toolTaskByCallID[callID] = stepID
	}

	update := TaskProgress{
		ID:     turnProgressTaskID,
		Title:  stepTitle,
		Status: TaskInProgress,
	}
	s.activeTasks[turnProgressTaskID] = update
	s.queueProgressUpdateLocked(update)

	if !s.progressPlanStarted && len(s.progressTaskOrder) >= 2 {
		s.progressPlanStarted = true
		// A single distinct title uses the compact rolling task. Once a second
		// distinct title exists, publish the observed rows so the renderer can
		// promote it to a bounded plan report. Replay each row's start before its
		// latest state so a quickly completed first step is not lost.
		for _, id := range s.progressTaskOrder {
			current := s.activeTasks[id]
			started := current
			started.Status = TaskInProgress
			s.queueProgressUpdateLocked(started)
			if current.Status != TaskInProgress || current.Title != started.Title {
				s.queueProgressUpdateLocked(current)
			}
		}
		if overflow, ok := s.activeTasks[progressOverflowTaskID]; ok {
			started := overflow
			started.Status = TaskInProgress
			s.queueProgressUpdateLocked(started)
		}
	} else if s.progressPlanStarted {
		s.queueProgressUpdateLocked(step)
	}
	logFallback := !usedMarker && !s.progressFallbackLogged
	if logFallback {
		s.progressFallbackLogged = true
	}
	s.mu.Unlock()
	if logFallback && log != nil {
		log.Debug("a tool started without a progress marker; using its fallback title",
			"tool", name, "title", title)
	}
	s.signalTaskUpdate()
}

// recordToolCompletion counts tool calls that returned, including calls that
// returned an error. Arguments and tool output are intentionally ignored.
func (s *turnState) recordToolCompletion(ev gwclient.Event) {
	var tool struct {
		ToolCallID string `json:"toolCallId"`
		IsError    bool   `json:"isError"`
	}
	if err := ev.Unmarshal(&tool); err != nil {
		return
	}
	if len(tool.ToolCallID) > maxToolCallIDBytes {
		return
	}
	callID := strings.TrimSpace(tool.ToolCallID)
	if callID == "" {
		return
	}

	s.mu.Lock()
	if s.terminal || !s.seenToolEnds.Add(callID) {
		s.mu.Unlock()
		return
	}
	s.executedTool = true
	s.clearRunningToolLocked(callID)
	delete(s.toolDeadlines, callID)
	s.lastActivity = time.Now()
	s.progressCompletedActionCount++
	stepID := s.toolTaskByCallID[callID]
	delete(s.toolTaskByCallID, callID)
	updated := false
	if stepID != "" {
		if tool.IsError {
			s.progressStepErrored[stepID] = true
		}
		if s.progressStepActive[stepID] > 0 {
			s.progressStepActive[stepID]--
		}
		if step, ok := s.activeTasks[stepID]; ok {
			if stepID != progressOverflowTaskID {
				base := s.progressStepBase[stepID]
				if base != "" {
					step.Title = progressStepTitle(base, s.progressStepCounts[stepID], s.progressStepTimeout[stepID])
				}
			}
			// A grouped row stays in progress while another call with the same
			// title is still running. Once the group is empty, any error in it
			// wins, so a failed command is not hidden by later successes.
			if s.progressStepActive[stepID] == 0 {
				if s.progressStepErrored[stepID] {
					step.Status = TaskError
				} else {
					step.Status = TaskComplete
				}
			} else {
				step.Status = TaskInProgress
			}
			s.activeTasks[stepID] = step
			if s.progressPlanStarted {
				s.queueProgressUpdateLocked(step)
				updated = true
			}
		}
	}
	s.mu.Unlock()
	if updated {
		s.signalTaskUpdate()
	}
}

// clearRunningToolLocked forgets an open tool call once it returns, so a notice
// about a blocked request never names a tool the turn has stopped waiting for.
// Callers hold s.mu.
func (s *turnState) clearRunningToolLocked(callID string) {
	if s.runningToolCall == callID {
		s.runningTool, s.runningToolCall = "", ""
		s.runningToolTimeout = 0
	}
}

// runningSummary describes a turn that is still running, for the notice about a
// request that had to wait behind it: how long it has been going and, while a
// tool call is open, what it is doing. Both parts are safe to publish — an
// elapsed time and a tool category, never prompt text, arguments or output.
func (s *turnState) runningSummary(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := make([]string, 0, 2)
	if !s.progressStartedAt.IsZero() {
		if elapsed := now.Sub(s.progressStartedAt); elapsed >= time.Second {
			parts = append(parts, elapsed.Round(time.Second).String())
		}
	}
	if s.runningTool != "" {
		tool := strings.ToLower(s.runningTool)
		if s.runningToolTimeout > 0 {
			tool += " with timeout " + formatToolTimeout(s.runningToolTimeout)
		}
		parts = append(parts, "currently "+tool)
	}
	return strings.Join(parts, ", ")
}

// noteActivity records that the turn is still making progress. Streaming text
// and thinking deltas, tool updates and lifecycle events all refresh it; a
// queued prompt computes its wait from this timestamp when no tool has an
// explicit timeout.
func (s *turnState) noteActivity() {
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

// admissionDeadline is when a queued prompt may stop waiting for this turn.
// A running tool with an explicit timeout gets that timeout plus a small grace
// so the tool can report its own result first. Otherwise the default is an
// inactivity budget: a streaming response keeps pushing the deadline forward.
func (s *turnState) admissionDeadline(now time.Time, idleWait time.Duration) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deadline time.Time
	for _, toolDeadline := range s.toolDeadlines {
		if toolDeadline.After(deadline) {
			deadline = toolDeadline
		}
	}
	if !deadline.IsZero() {
		return deadline.Add(toolTimeoutGrace)
	}
	last := s.lastActivity
	if last.IsZero() {
		last = now
	}
	return last.Add(idleWait)
}

func (s *turnState) markProgressStarted() {
	s.mu.Lock()
	s.setProgressStartedAtLocked(time.Now())
	s.mu.Unlock()
}

// setProgressStartedAtLocked records the first observed start only. Callers hold s.mu.
func (s *turnState) setProgressStartedAtLocked(startedAt time.Time) {
	if s.progressStartedAt.IsZero() {
		s.progressStartedAt = startedAt
	}
}

func (s *turnState) captureProgressElapsedLocked(endedAt time.Time) {
	if s.progressElapsedCaptured {
		return
	}
	s.setProgressStartedAtLocked(endedAt)
	s.progressElapsed = max(endedAt.Sub(s.progressStartedAt), time.Duration(0))
	s.progressElapsedCaptured = true
}

// rememberProgressTitleLocked keeps at most six unique safe titles for expanded
// details. Callers hold s.mu.
func (s *turnState) rememberProgressTitleLocked(title string) {
	s.progressActionCount++
	if len(s.progressActionTitles) < maxProgressDetailTitles && !slices.Contains(s.progressActionTitles, title) {
		s.progressActionTitles = append(s.progressActionTitles, title)
	}
}

// queueProgressUpdateLocked keeps the first unsent start and the latest state
// for each task, so a fast step can still show both its start and completion.
// Once a start has reached the renderer, later updates replace one another.
// Callers hold s.mu; the queue is bounded by the number of report rows.
func (s *turnState) queueProgressUpdateLocked(update TaskProgress) {
	first, latest := -1, -1
	for i, pending := range s.pendingTasks {
		if pending.ID == update.ID {
			if first < 0 {
				first = i
			}
			latest = i
		}
	}
	if s.progressStartsSent[update.ID] {
		if latest >= 0 {
			s.pendingTasks[latest] = update
		} else if len(s.pendingTasks) < maxPendingTaskUpdates {
			s.pendingTasks = append(s.pendingTasks, update)
		}
		return
	}

	if update.Status == TaskInProgress {
		if first < 0 {
			if len(s.pendingTasks) < maxPendingTaskUpdates {
				s.pendingTasks = append(s.pendingTasks, update)
			}
			return
		}
		if first == latest {
			if s.pendingTasks[first] != update && len(s.pendingTasks) < maxPendingTaskUpdates {
				s.pendingTasks = append(s.pendingTasks, update)
			}
			return
		}
		s.pendingTasks[latest] = update
		return
	}

	if latest >= 0 {
		if s.pendingTasks[latest].Status == TaskInProgress {
			if len(s.pendingTasks) < maxPendingTaskUpdates {
				s.pendingTasks = append(s.pendingTasks, update)
			}
		} else {
			s.pendingTasks[latest] = update
		}
		return
	}
	if len(s.pendingTasks) < maxPendingTaskUpdates {
		s.pendingTasks = append(s.pendingTasks, update)
	}
}

// finishProgressTask closes the turn's summary and any published tool steps.
func (s *turnState) finishProgressTask(status TaskProgressStatus) {
	s.finishProgressTaskAt(status, time.Now())
}

func (s *turnState) finishProgressTaskAt(status TaskProgressStatus, endedAt time.Time) {
	s.mu.Lock()
	if s.progressFinalized {
		s.mu.Unlock()
		return
	}
	s.captureProgressElapsedLocked(endedAt)
	s.terminal = true
	if !s.settled {
		s.settled = true
		s.pendingTerminalStatus = status
	} else if status == TaskError {
		s.pendingTerminalStatus = TaskError
	}
	updated := s.finalizeProgressLocked()
	s.mu.Unlock()
	if updated {
		s.signalTaskUpdate()
	}
}

// finalizeProgressLocked publishes the saved terminal state once outstanding
// abort requests have resolved. Callers hold s.mu.
func (s *turnState) finalizeProgressLocked() bool {
	if !s.settled || s.abortPending != 0 || s.progressFinalized {
		return false
	}
	status := s.pendingTerminalStatus
	if status == "" {
		status = TaskComplete
	}
	if status == TaskComplete && s.aborted {
		status = TaskError
	}
	s.progressFinalized = true
	update, exists := s.activeTasks[turnProgressTaskID]
	if exists {
		update.Status = status
		update.Title = summarizeProgressMetrics(status, s.progressCompletedActionCount, s.progressElapsed)
		if status == TaskComplete {
			update.Details = progressDetails(s.progressActionTitles, s.progressActionCount)
		}
		if status == TaskError {
			update.Details = "The turn ended before it completed."
		}
		delete(s.activeTasks, turnProgressTaskID)
		s.queueProgressUpdateLocked(update)
	}
	if s.progressPlanStarted {
		for _, id := range s.progressTaskOrder {
			step, ok := s.activeTasks[id]
			if !ok {
				continue
			}
			if step.Status == TaskInProgress {
				if s.progressStepErrored[id] {
					step.Status = TaskError
				} else {
					step.Status = status
				}
			}
			s.activeTasks[id] = step
			s.queueProgressUpdateLocked(step)
			delete(s.activeTasks, id)
		}
		if step, ok := s.activeTasks[progressOverflowTaskID]; ok {
			if step.Status == TaskInProgress {
				if s.progressStepErrored[progressOverflowTaskID] {
					step.Status = TaskError
				} else {
					step.Status = status
				}
			}
			s.queueProgressUpdateLocked(step)
			delete(s.activeTasks, progressOverflowTaskID)
		}
	} else {
		for id := range s.activeTasks {
			delete(s.activeTasks, id)
		}
	}
	return exists
}

// beginAbort prevents a concurrent settle event from publishing completion
// before the gateway confirms whether the abort took effect.
func (s *turnState) beginAbort() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.progressFinalized {
		return false
	}
	s.abortPending++
	return true
}

func (s *turnState) resolveAbort(tracked, stopped bool) {
	if !tracked {
		return
	}
	s.mu.Lock()
	if s.abortPending > 0 {
		s.abortPending--
	}
	if stopped {
		s.aborted = true
	}
	updated := s.finalizeProgressLocked()
	closeDone := s.donePending && s.abortPending == 0
	if closeDone {
		s.donePending = false
	}
	s.mu.Unlock()
	if updated {
		s.signalTaskUpdate()
	}
	if closeDone {
		s.closeDone()
	}
	select {
	case s.abortResolvedCh <- struct{}{}:
	default:
	}
}

func (s *turnState) waitAbortResolution(ctx context.Context) error {
	for {
		s.mu.Lock()
		pending := s.abortPending > 0
		s.mu.Unlock()
		if !pending {
			return nil
		}
		select {
		case <-s.abortResolvedCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func safeToolTitle(toolName string) string {
	title := trimProgressTitle(taskTitle(toolName))
	if title == "" {
		return "Using a tool"
	}
	return title
}

func summarizeProgressMetrics(status TaskProgressStatus, actionCount int, elapsed time.Duration) string {
	label := "Completed"
	if status == TaskError {
		label = "Incomplete"
	}
	actionLabel := "actions"
	if actionCount == 1 {
		actionLabel = "action"
	}
	duration := "<1s"
	if elapsed >= time.Second {
		duration = elapsed.Round(time.Second).String()
	}
	return fmt.Sprintf("%s · %d %s · %s", label, actionCount, actionLabel, duration)
}

// progressStepKey separates rows that share a title but have different explicit
// tool timeouts, because the timeout is part of what the card shows.
func progressStepKey(title string, timeout time.Duration) string {
	return title + "\x00" + timeout.String()
}

// toolTimeout reads an optional tool timeout from the start event arguments.
// Pi's bash tool specifies timeout in seconds; no timeout means the tool has no
// deadline of its own, so the default inactivity budget applies.
func toolTimeout(args json.RawMessage) time.Duration {
	if len(args) == 0 {
		return 0
	}
	var value struct {
		Timeout float64 `json:"timeout"`
	}
	if err := json.Unmarshal(args, &value); err != nil {
		return 0
	}
	if value.Timeout <= 0 || value.Timeout > maxToolTimeoutSeconds {
		return 0
	}
	return time.Duration(value.Timeout * float64(time.Second))
}

// formatToolTimeout is the compact form shown beside a running tool.
func formatToolTimeout(timeout time.Duration) string {
	if timeout < time.Minute {
		return timeout.String()
	}
	timeout = timeout.Round(time.Second)
	hours := timeout / time.Hour
	minutes := (timeout % time.Hour) / time.Minute
	seconds := (timeout % time.Minute) / time.Second
	switch {
	case hours > 0 && minutes == 0 && seconds == 0:
		return fmt.Sprintf("%dh", hours)
	case hours > 0:
		return fmt.Sprintf("%dh%dm", hours, minutes)
	case seconds == 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return fmt.Sprintf("%dm%ds", minutes, seconds)
	}
}

// progressStepTitle adds the repeat count and an explicit tool timeout when
// present. The base title is already bounded; leave room for the suffix so the
// rendered task title stays within maxProgressTitleRunes.
func progressStepTitle(title string, count int, timeout time.Duration) string {
	var suffix string
	switch {
	case count > 1 && timeout > 0:
		suffix = fmt.Sprintf(" (×%d, timeout %s)", count, formatToolTimeout(timeout))
	case count > 1:
		suffix = fmt.Sprintf(" (×%d)", count)
	case timeout > 0:
		suffix = " (timeout " + formatToolTimeout(timeout) + ")"
	}
	if suffix == "" {
		return title
	}
	room := max(maxProgressTitleRunes-len([]rune(suffix)), 1)
	runes := []rune(title)
	if len(runes) > room {
		if room > 1 {
			title = string(runes[:room-1]) + "…"
		} else {
			title = string(runes[:room])
		}
	}
	return title + suffix
}

func progressDetails(titles []string, total int) string {
	if len(titles) == 0 || total <= 0 {
		return ""
	}
	lines := []string{"Completed actions:"}
	for _, title := range titles {
		lines = append(lines, "• "+title)
	}
	if total > len(titles) {
		lines = append(lines, fmt.Sprintf("• %d additional action(s) not listed", total-len(titles)))
	}
	details := strings.Join(lines, "\n")
	runes := []rune(details)
	if len(runes) > maxProgressDetailsRunes {
		return string(runes[:maxProgressDetailsRunes-1]) + "…"
	}
	return details
}

func taskTitle(toolName string) string {
	switch strings.ToLower(toolName) {
	case "read":
		return "Reading files"
	case "write", "edit":
		return "Updating files"
	case "bash":
		return "Running a command"
	case "grep", "find":
		return "Searching files"
	case "ls":
		return "Listing files"
	default:
		name := strings.Join(strings.Fields(toolName), " ")
		if name == "" {
			return "Using a tool"
		}
		title := "Using " + name
		if runes := []rune(title); len(runes) > maxProgressTitleRunes {
			title = string(runes[:maxProgressTitleRunes-1]) + "…"
		}
		return title
	}
}

func (s *turnState) appendAssistantDelta(delta string) {
	s.mu.Lock()
	if s.messageDecided {
		wrote := s.appendDecidedLocked(delta)
		s.mu.Unlock()
		if wrote {
			s.signalText()
		}
		return
	}

	s.rawMessage.WriteString(delta)
	raw := s.rawMessage.String()
	if titles, rest, consumed := consumeLeadingProgressMarkers(raw); consumed {
		s.queueProgressTitlesLocked(titles)
		raw = rest
		s.rawMessage.Reset()
		s.rawMessage.WriteString(raw)
		if raw == "" {
			s.mu.Unlock()
			return
		}
	}
	only, incomplete := progressMarkerPrefix(raw)
	if only || incomplete {
		s.mu.Unlock()
		return
	}
	// The message contains something besides progress markers, so it was
	// ordinary text all along. Show the held prefix, including any markers it
	// happens to quote, and stream the rest normally.
	s.messageDecided = true
	s.rawMessage.Reset()
	wrote := s.appendDecidedLocked(raw)
	s.mu.Unlock()
	if wrote {
		s.signalText()
	}
}

// appendDecidedLocked appends text from a message that is already known to be
// ordinary text, holding back a possible trailing progress marker. A marker on
// its own line at the end of the message is metadata; keeping it out of the
// stream until the message ends means it never appears in Slack, even briefly.
func (s *turnState) appendDecidedLocked(text string) bool {
	if text == "" {
		return false
	}
	s.messageTail += text
	hold, ok := trailingMarkerHoldStart(s.messageTail)
	if !ok {
		if s.messageTail == "" {
			return false
		}
		text = s.messageTail
		s.messageTail = ""
		return s.appendLocked(text)
	}
	if hold >= len(s.messageTail) {
		return false
	}
	text = s.messageTail[:hold]
	s.messageTail = s.messageTail[hold:]
	return s.appendLocked(text)
}

// progressMarkerPrefix reports whether text seen so far could still be a
// progress-marker-only assistant message. incomplete is true when the text ends
// inside a possible marker; only is true when everything seen is whitespace or
// complete markers. Both mean more deltas may still decide the question.
func progressMarkerPrefix(text string) (only, incomplete bool) {
	for {
		text = strings.TrimLeftFunc(text, unicode.IsSpace)
		if text == "" {
			return true, false
		}
		if strings.HasPrefix(text, progressMarkerOpen) {
			rest := text[len(progressMarkerOpen):]
			_, after, ok := strings.Cut(rest, progressMarkerClose)
			if !ok {
				return false, true
			}
			text = after
			continue
		}
		if progressMarkerPrefixSuffixLen(text, progressMarkerOpen) == len(text) {
			return false, true
		}
		return false, false
	}
}

func progressMarkerPrefixSuffixLen(text, marker string) int {
	max := min(len(text), len(marker)-1)
	for n := max; n > 0; n-- {
		if strings.HasSuffix(text, marker[:n]) {
			return n
		}
	}
	return 0
}

func trimProgressTitle(text string) string {
	title := strings.Join(strings.Fields(text), " ")
	if title == "" || containsCredentialLikeText(title) || strings.ContainsAny(title, "`$|;&=/\\{}[]") || strings.Contains(title, "--") {
		return ""
	}
	if runes := []rune(title); len(runes) > maxProgressTitleRunes {
		return string(runes[:maxProgressTitleRunes-1]) + "…"
	}
	return title
}

// Short authentication-code labels are sensitive even when their values are
// too short to trip the opaque-token length checks below. Generic "code" labels
// require a nearby numeric value. Whole-word matching avoids rejecting ordinary
// phrases such as "spinning up a service" or "review the code changes".
var (
	shortCredentialCodeCue = regexp.MustCompile(`(?i)\b(?:pin|otp|totp|hotp|pass[\s-]?code|one[\s-]?time[\s-]?(?:code|password|pass[\s-]?code)|verification[\s-]?code|security[\s-]?code|recovery[\s-]?code|access[\s-]?code|auth(?:entication)?[\s-]?code|mfa[\s-]?code|2fa[\s-]?code|two[\s-]?factor[\s-]?code)\b`)
	shortNumericCodeLabel  = regexp.MustCompile(`(?i)(?:\bcode\b.{0,24}\b\d{3,10}\b|\b\d{3,10}\b.{0,24}\bcode\b)`)
)

func containsCredentialLikeText(text string) bool {
	lower := strings.ToLower(strings.Join(strings.Fields(text), " "))
	if shortCredentialCodeCue.MatchString(lower) || shortNumericCodeLabel.MatchString(lower) {
		return true
	}
	for _, cue := range []string{
		"password", "passwd", "secret", "token", "credential", "authorization", "bearer",
		"api key", "api_key", "api-key", "access key", "access_key", "access-key",
		"private key", "private_key",
	} {
		if strings.Contains(lower, cue) {
			return true
		}
	}

	for field := range strings.FieldsSeq(text) {
		field = strings.Trim(field, `"'(),[]{}<>;`)
		runes := []rune(field)
		digits := false
		for _, r := range runes {
			digits = digits || unicode.IsDigit(r)
		}
		// Long opaque tokens are much more likely to be keys or IDs than useful
		// action titles. Fall back instead of trying to redact them heuristically.
		if len(runes) >= 16 || (len(runes) >= 12 && digits) {
			return true
		}
	}
	return false
}

// finishMessageText decides how to treat the current assistant message. Leading
// progress markers supply titles for upcoming tool starts even when prose
// follows; a message made only of markers is not shown. A marker block on its
// own lines at the end of the message is also metadata and supplies its title,
// while a marker between sentences stays literal, so prose that quotes one is
// not altered.
func (s *turnState) finishMessageText() {
	s.mu.Lock()
	raw := s.rawMessage.String()
	s.rawMessage.Reset()
	decided := s.messageDecided
	s.messageDecided = false
	tail := s.messageTail
	s.messageTail = ""

	var wrote bool
	if !decided && raw != "" {
		if titles, rest, consumed := consumeLeadingProgressMarkers(raw); consumed {
			s.queueProgressTitlesLocked(titles)
			raw = rest
		}
		if strings.TrimSpace(raw) == "" {
			raw = ""
		}
		if raw != "" {
			if titles, ok := markerOnlyTitles(raw); ok {
				s.queueProgressTitlesLocked(titles)
				raw = ""
			} else if titles, rest, consumed := consumeTrailingProgressMarkers(raw); consumed {
				s.queueProgressTitlesLocked(titles)
				raw = rest
			} else if start, content, ok := trailingProgressMarker(raw); ok && !validProgressMarkerContent(content) {
				// Preserve the old safety rule for an unfinished marker whose
				// content is oversized or credential-like: drop that tail instead
				// of echoing it into the reply.
				raw = raw[:start]
			}
		}
	} else if tail != "" {
		// The message was already streaming, so the tail is the held suffix that
		// may still be a trailing marker. Use the whole message for fence
		// detection: the fence may have opened before the held suffix.
		full := s.currentMessage.String() + tail
		if titles, rest, consumed := consumeTrailingProgressMarkers(full); consumed {
			s.queueProgressTitlesLocked(titles)
			current := s.currentMessage.String()
			switch {
			case rest == current:
				tail = ""
			case strings.HasPrefix(rest, current):
				tail = rest[len(current):]
			default:
				// The held suffix cannot be reconciled with what already
				// streamed; leave it out and let Finish correct the reply.
				tail = ""
			}
		} else if start, content, ok := trailingProgressMarker(tail); ok && !validProgressMarkerContent(content) {
			tail = tail[:start]
		}
	}
	if raw != "" {
		wrote = s.appendLocked(raw)
	}
	if strings.TrimSpace(tail) != "" {
		wrote = s.appendLocked(tail) || wrote
	}
	s.mu.Unlock()
	if wrote {
		s.signalText()
	}
}

// consumeLeadingProgressMarkers removes complete progress markers at the start
// of an assistant message and returns their titles. A marker at the start is
// metadata even when prose follows, so the prose is shown and the marker is
// not. A marker after prose but not in a trailing marker block stays literal
// because it may be quoted; markerOnlyTitles still handles a message made only
// of markers, and consumeTrailingProgressMarkers handles an end-of-message
// block.
func consumeLeadingProgressMarkers(text string) (titles []string, rest string, consumed bool) {
	rest = text
	for {
		trimmed := strings.TrimLeftFunc(rest, unicode.IsSpace)
		if !strings.HasPrefix(trimmed, progressMarkerOpen) {
			if consumed {
				rest = trimmed
			}
			return titles, rest, consumed
		}
		afterOpen := trimmed[len(progressMarkerOpen):]
		before, after, ok := strings.Cut(afterOpen, progressMarkerClose)
		if !ok {
			return titles, trimmed, consumed
		}
		if title := progressMarkerTitle(before); title != "" {
			titles = append(titles, title)
		}
		rest = after
		consumed = true
	}
}

// stripLeadingProgressMarkers is consumeLeadingProgressMarkers for callers that
// only need the text. It leaves an inline marker after prose alone.
func stripLeadingProgressMarkers(text string) string {
	_, rest, consumed := consumeLeadingProgressMarkers(text)
	if !consumed {
		return text
	}
	return rest
}

// markerOnlyTitles returns the titles of a message that consists only of
// progress markers and whitespace. ok is false as soon as any other text is
// present, which keeps a marker quoted inside prose from being treated.
func markerOnlyTitles(text string) (titles []string, ok bool) {
	for {
		text = strings.TrimSpace(text)
		if text == "" {
			return titles, true
		}
		if !strings.HasPrefix(text, progressMarkerOpen) {
			return nil, false
		}
		rest := text[len(progressMarkerOpen):]
		before, after, ok := strings.Cut(rest, progressMarkerClose)
		if !ok {
			return nil, false
		}
		if title := progressMarkerTitle(before); title != "" {
			titles = append(titles, title)
		}
		text = after
	}
}

// trailingProgressMarker returns the first marker that never closes, so an
// unfinished marker at the end of an otherwise literal message can still be
// checked against the safety rules.
func trailingProgressMarker(text string) (start int, content string, ok bool) {
	offset := 0
	for {
		i := strings.Index(text[offset:], progressMarkerOpen)
		if i < 0 {
			return 0, "", false
		}
		start = offset + i
		contentStart := start + len(progressMarkerOpen)
		end := strings.Index(text[contentStart:], progressMarkerClose)
		if end < 0 {
			return start, text[contentStart:], true
		}
		offset = contentStart + end + len(progressMarkerClose)
	}
}

// textLine is one line of an assistant message and its byte offsets in the
// message. end excludes the newline (and a preceding carriage return).
type textLine struct {
	start   int
	end     int
	content string
}

func splitTextLines(text string) []textLine {
	lines := make([]textLine, 0, strings.Count(text, "\n")+1)
	start := 0
	for i := 0; i <= len(text); i++ {
		if i < len(text) && text[i] != '\n' {
			continue
		}
		end := i
		if end > start && text[end-1] == '\r' {
			end--
		}
		lines = append(lines, textLine{start: start, end: end, content: text[start:end]})
		start = i + 1
	}
	return lines
}

// fencedLines reports, for every line, whether the line is inside a fenced code
// block. A marker quoted in a fence is not metadata.
func fencedLines(lines []textLine) []bool {
	inFence := make([]bool, len(lines))
	fence := false
	for i, line := range lines {
		inFence[i] = fence
		trimmed := strings.TrimSpace(line.content)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = !fence
		}
	}
	return inFence
}

// completeTrailingMarkerLine parses a line that consists only of complete
// progress markers and spaces. ok is true even when a marker's content is not a
// usable title, because the line is still metadata.
func completeTrailingMarkerLine(line string) (titles []string, ok bool) {
	trimmed := strings.TrimSpace(line)
	for trimmed != "" {
		if !strings.HasPrefix(trimmed, progressMarkerOpen) {
			return nil, false
		}
		rest := trimmed[len(progressMarkerOpen):]
		before, after, ok := strings.Cut(rest, progressMarkerClose)
		if !ok {
			return nil, false
		}
		titles = append(titles, progressMarkerTitle(before))
		trimmed = strings.TrimSpace(after)
	}
	return titles, len(titles) > 0
}

// consumeTrailingProgressMarkers removes a block of complete progress markers
// that ends an assistant message. A marker must occupy its own line: a marker
// after prose on the same line is quoted text and stays literal. Blank lines
// around the block and the whitespace that separates it from the prose are
// removed with it.
func consumeTrailingProgressMarkers(text string) (titles []string, rest string, consumed bool) {
	lines := splitTextLines(text)
	inFence := fencedLines(lines)
	i := len(lines) - 1
	for i >= 0 && strings.TrimSpace(lines[i].content) == "" {
		i--
	}
	var groups [][]string
	first := len(lines)
	for i >= 0 {
		if strings.TrimSpace(lines[i].content) == "" {
			i--
			continue
		}
		if inFence[i] {
			break
		}
		lineTitles, ok := completeTrailingMarkerLine(lines[i].content)
		if !ok {
			break
		}
		groups = append(groups, lineTitles)
		first = i
		i--
	}
	if first == len(lines) {
		return nil, text, false
	}
	start := lines[first].start
	for start > 0 {
		switch text[start-1] {
		case ' ', '\t', '\r', '\n':
			start--
			continue
		}
		break
	}
	for _, group := range slices.Backward(groups) {
		for _, title := range group {
			if title != "" {
				titles = append(titles, title)
			}
		}
	}
	return titles, text[:start], true
}

// trailingMarkerHoldStart reports where a still-streaming message must stop
// being rendered because the rest could become a trailing marker block. The
// hold includes the whitespace that separates the block from the prose, so
// consuming the marker also removes the dangling blank lines.
func trailingMarkerHoldStart(text string) (int, bool) {
	lines := splitTextLines(text)
	i := len(lines) - 1
	for i >= 0 && strings.TrimSpace(lines[i].content) == "" {
		i--
	}
	if i < 0 || !trailingMarkerCandidateLine(lines[i].content) {
		return 0, false
	}
	first := i
	for i--; i >= 0; i-- {
		if strings.TrimSpace(lines[i].content) == "" {
			first = i
			continue
		}
		if !trailingMarkerCandidateLine(lines[i].content) {
			break
		}
		first = i
	}
	start := lines[first].start
	for start > 0 {
		switch text[start-1] {
		case ' ', '\t', '\r', '\n':
			start--
			continue
		}
		break
	}
	return start, true
}

// trailingMarkerCandidateLine reports whether a line could still become a
// trailing progress marker. A complete marker followed by other text on the
// same line is ordinary prose; a partial marker is only held while its content
// can still be a bounded single-line title.
func trailingMarkerCandidateLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for trimmed != "" {
		if strings.HasPrefix(trimmed, progressMarkerOpen) {
			rest := trimmed[len(progressMarkerOpen):]
			_, after, ok := strings.Cut(rest, progressMarkerClose)
			if !ok {
				return len([]rune(rest)) <= maxProgressTitleRunes+2
			}
			trimmed = strings.TrimSpace(after)
			continue
		}
		return progressMarkerPrefixSuffixLen(trimmed, progressMarkerOpen) == len(trimmed)
	}
	return true
}

// stripProgressMarkers removes marker metadata from a standalone text, used for
// the authoritative answer and recovery. Leading markers and a trailing marker
// block are metadata; a marker between sentences stays literal.
func stripProgressMarkers(text string) string {
	text = stripLeadingProgressMarkers(text)
	if _, rest, consumed := consumeTrailingProgressMarkers(text); consumed {
		return rest
	}
	return text
}

func validProgressMarkerContent(content string) bool {
	return len([]rune(content)) <= maxProgressTitleRunes && !containsCredentialLikeText(content)
}

// progressMarkerTitle turns marker content into a task title, or "" when the
// content is not valid metadata. Overlong content is rejected rather than
// truncated, matching the marker contract.
func progressMarkerTitle(content string) string {
	if len([]rune(content)) > maxProgressTitleRunes {
		return ""
	}
	return trimProgressTitle(content)
}

func (s *turnState) queueProgressTitlesLocked(titles []string) {
	for _, title := range titles {
		if len(s.pendingProgress) >= maxPendingProgressTitles {
			return
		}
		s.pendingProgress = append(s.pendingProgress, title)
	}
}

// onlyProgressMarkers reports that the raw assistant text was non-empty and
// consisted only of progress markers. A model that stops there has not answered
// and, in the observed failure mode, intended to call a tool next.
func onlyProgressMarkers(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	_, ok := markerOnlyTitles(text)
	return ok
}

func (s *turnState) finishOpenTasks() {
	s.finishMessageText()
	s.mu.Lock()
	if s.settled || s.progressFinalized {
		s.mu.Unlock()
		return
	}
	s.captureProgressElapsedLocked(time.Now())
	s.terminal = true
	s.settled = true
	s.pendingTerminalStatus = TaskError
	updated := s.finalizeProgressLocked()
	s.mu.Unlock()
	if updated {
		s.signalTaskUpdate()
	}
}

func (s *turnState) signalTaskUpdate() {
	select {
	case s.taskCh <- struct{}{}:
	default:
	}
}

func (s *turnState) takeTaskUpdates() []TaskProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingTasks) == 0 {
		return nil
	}
	updates := append([]TaskProgress(nil), s.pendingTasks...)
	if s.progressStartsSent == nil {
		s.progressStartsSent = make(map[string]bool)
	}
	for _, update := range updates {
		if update.Status == TaskInProgress {
			s.progressStartsSent[update.ID] = true
		}
	}
	s.pendingTasks = nil
	return updates
}

// sealMessageSegment marks the boundary after an assistant message that ended
// in a tool call, so the renderer finalizes that message instead of appending
// the next narration to it. A textless message (only markers) has no segment.
func (s *turnState) sealMessageSegment(stopReason string, assistant bool) {
	if !assistant || stopReason != "toolUse" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentMessage.Len() == 0 || s.segmentSealed {
		return
	}
	s.pendingEnds = append(s.pendingEnds, s.pending.Len())
	s.segmentSealed = true
}

func (s *turnState) startMessage() {
	s.finishMessageText()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentMessage.Len() > 0 {
		// message_end normally seals a tool-call message. A missing frame must
		// not merge it into the next assistant message.
		if !s.segmentSealed {
			s.pendingEnds = append(s.pendingEnds, s.pending.Len())
		}
		s.messages = append(s.messages, s.currentMessage.String())
		s.currentMessage.Reset()
	}
	s.messageOpen = true
	s.segmentSealed = false
}

func (s *turnState) append(delta string) {
	if delta == "" {
		return
	}
	s.mu.Lock()
	wrote := s.appendLocked(delta)
	s.mu.Unlock()
	if wrote {
		s.signalText()
	}
}

func (s *turnState) appendLocked(delta string) bool {
	if delta == "" {
		return false
	}
	s.pending.WriteString(delta)
	s.currentMessage.WriteString(delta)
	return true
}

func (s *turnState) signalText() {
	s.firstTextOnce.Do(func() { close(s.firstTextCh) })
	s.textOnce.Do(func() { close(s.textCh) })
}

func (s *turnState) replace(text string) {
	text = stripProgressMarkers(text)
	s.mu.Lock()
	s.rawMessage.Reset()
	s.messageDecided = false
	s.messageTail = ""
	s.segmentSealed = false
	s.messageOpen = true
	s.pendingEnds = nil
	s.pendingProgress = nil
	if text == "" {
		s.mu.Unlock()
		return
	}
	combined := text
	if len(s.messages) > 0 {
		combined = strings.Join(s.messages, assistantMessageSeparator) + assistantMessageSeparator + text
	}
	s.pending.Reset()
	// Delta is append-only: send only an unseen suffix. A divergent final is
	// corrected by Renderer.Finish instead of duplicating already-shown text.
	shown := s.shown.String()
	if strings.HasPrefix(combined, shown) {
		s.pending.WriteString(combined[len(shown):])
	}
	s.currentMessage.Reset()
	s.currentMessage.WriteString(text)
	s.mu.Unlock()
	s.signalText()
}

func (s *turnState) markWork() {
	s.mu.Lock()
	s.work = true
	s.started = true
	s.mu.Unlock()
	s.workOnce.Do(func() { close(s.workCh) })
}

// doneProgressStatus is how the task card ends. It uses the same terminal
// outcome as the reply, so a truncation, abort or provider failure after
// partial text does not leave a successful card behind.
func (s *turnState) doneProgressStatus() TaskProgressStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outcome.taskFailed(strings.TrimSpace(s.streamedText()) != "") {
		return TaskError
	}
	return TaskComplete
}

func (s *turnState) markDone() {
	s.finishMessageText()
	s.mu.Lock()
	s.eventDone = true
	s.mu.Unlock()
	s.finishProgressTask(s.doneProgressStatus())
	s.mu.Lock()
	s.pendingProgress = nil
	s.seenToolCalls.Clear()
	s.seenToolEnds.Clear()
	s.terminal = true
	closeDone := s.abortPending == 0
	if !closeDone {
		s.donePending = true
	}
	s.mu.Unlock()
	if closeDone {
		s.closeDone()
	}
}

func (s *turnState) closeDone() {
	s.doneOnce.Do(func() { close(s.doneCh) })
}

func (s *turnState) finish() {
	s.finishOnce.Do(func() {
		s.mu.Lock()
		s.terminal = true
		s.rawMessage.Reset()
		s.messageDecided = false
		s.messageTail = ""
		s.segmentSealed = false
		s.messageOpen = false
		s.pendingEnds = nil
		s.seenToolCalls.Clear()
		s.seenToolEnds.Clear()
		s.pendingProgress = nil
		s.progressActionTitles = nil
		s.mu.Unlock()
		close(s.finishedCh)
	})
}

// sessionDeleted reports that the session was deleted while this turn ran.
func (s *turnState) sessionDeleted() bool { return s.deleted.Load() }

func newPromptTurnState() *turnState {
	st := newTurnState()
	st.promptReservation = true
	return st
}

func (s *turnState) done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventDone
}

func (s *turnState) sawWork() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.work
}

// text is everything the turn produced, as streamed.
func (s *turnState) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamedText()
}

// authoritativeText returns the gateway's authoritative text for the last
// assistant message. Earlier messages were narration and are already rendered
// as their own messages, so joining them here would repeat them in the answer.
// An empty final falls back to the last streamed message.
func (s *turnState) authoritativeText(final string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	final = stripProgressMarkers(final)
	if final == "" {
		return s.lastMessageTextLocked()
	}
	return final
}

// lastMessageTextLocked is the text of the last assistant message only, while
// the mutex is held.
func (s *turnState) lastMessageTextLocked() string {
	if s.currentMessage.Len() > 0 {
		return s.currentMessage.String()
	}
	if s.messageOpen {
		// The last message has begun but produced no visible text (for example
		// one made only of progress markers). An earlier narration is not an
		// answer for it.
		return ""
	}
	if n := len(s.messages); n > 0 {
		return s.messages[n-1]
	}
	return ""
}

// lastMessageText is the text of the last assistant message only. Narration
// messages are separate Slack messages and must not be folded into the answer.
func (s *turnState) lastMessageText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastMessageTextLocked()
}

// streamedText joins all streamed message text while the mutex is held.
func (s *turnState) streamedText() string {
	prior := strings.Join(s.messages, assistantMessageSeparator)
	current := s.currentMessage.String()
	switch {
	case prior == "":
		return current
	case current == "":
		return prior
	default:
		return prior + assistantMessageSeparator + current
	}
}

// hasPending reports whether there is text waiting for the renderer.
func (s *turnState) hasPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending.Len() > 0 || len(s.pendingEnds) > 0 || len(s.pendingTasks) > 0
}

// renderSegment is visible text from one assistant message. end marks a message
// that ended in a tool call: the renderer must finalize that message before the
// next segment starts.
type renderSegment struct {
	text string
	end  bool
}

type renderBatch struct {
	segments []renderSegment
}

// takeRenderBatch returns and clears the text and message boundaries produced
// since the last call. Boundaries are byte offsets in the pending text, so text
// from several messages that completed within one render tick stays separate.
func (s *turnState) takeRenderBatch() renderBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := s.pending.String()
	s.pending.Reset()
	ends := s.pendingEnds
	s.pendingEnds = nil
	var out renderBatch
	prev := 0
	for _, at := range ends {
		if at < prev {
			at = prev
		}
		if at > len(text) {
			at = len(text)
		}
		out.segments = append(out.segments, renderSegment{text: text[prev:at], end: true})
		prev = at
	}
	if prev < len(text) {
		out.segments = append(out.segments, renderSegment{text: text[prev:]})
	}
	s.shown.WriteString(text)
	return out
}

func (s *turnState) hasPendingTaskUpdates() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pendingTasks) > 0
}

// takePending returns and clears the text produced since the last call.
func (s *turnState) takePending() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.pending.String()
	s.pending.Reset()
	s.pendingEnds = nil
	s.shown.WriteString(out)
	return out
}

// waitStarted blocks until the turn shows signs of life, ends, or grace
// expires. Timing out is not an error: the caller decides what an apparently
// silent turn means.
func (s *turnState) waitStarted(ctx context.Context, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-s.workCh:
	case <-s.doneCh:
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// stripANSI removes ANSI escape sequences, which pi extensions put in status
// and notification text: observed verbatim as `\x1b[38;5;241mLSP Inactive\x1b[39m`.
// Slack renders them literally, and they are noise in a journal.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		// CSI: ESC [ , parameters, then a final byte in @..~
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			i = min(j+1, len(s))
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// onEvent routes one gateway event to the turn it belongs to. It runs on the
// connection's read goroutine.
func (th *thread) onEvent(ev gwclient.Event) {
	th.onEventWithClient(ev, nil, th.sessionEpoch.Load())
}

// onEventWithClient also hands the connection to an observed-turn renderer so
// it can stop waiting if the gateway connection dies.
func (th *thread) onEventWithClient(ev gwclient.Event, client *gwclient.Client, epoch uint64) {
	th.onSessionEventWithClient("", ev, client, epoch)
}

// onSessionEvent ignores frames from a connection whose session identity is no
// longer the thread's. A late deletion revokes only the old path's binding; it
// must not complete a turn or clear the successor's row.
func (th *thread) onSessionEvent(sessionPath string, ev gwclient.Event) {
	th.onSessionEventWithClient(sessionPath, ev, nil, th.sessionEpoch.Load())
}

// onSessionEventWithClient keeps both the session identity and connection
// generation attached to each callback, while passing the client to any
// observed-turn renderer started from that callback.
func (th *thread) onSessionEventWithClient(sessionPath string, ev gwclient.Event, client *gwclient.Client, epoch uint64) {
	if sessionPath != "" && th.snapshot().SessionPath != sessionPath {
		if ev.Type == "gw_session_state" {
			if state, err := ev.SessionState(); err == nil && state.State == protocol.SessionStateDeleted {
				go th.revokeDeletedSessionBinding(context.Background(), sessionPath)
			}
		}
		if shouldLogGatewayEvent(ev) {
			th.log.Debug("ignoring an event from a session this thread no longer owns",
				"type", ev.Type, "session", sessionPath)
		}
		return
	}
	if epoch != th.sessionEpoch.Load() || th.sessionChanging.Load() {
		return
	}
	// A compaction is not a turn's output, and its consequence outlives the turn
	// it happened in: it replaces the conversation with a summary, which is where
	// an adopted session's instruction lives. It is applied to the thread rather
	// than to the turn, and it does no I/O — the read goroutine must not block.
	if ev.Type == "compaction_end" && compactionSucceeded(ev) {
		th.instructionDiscarded()
	}
	var cur *turnState
	for {
		cur = th.cur.Load()
		if ev.Type == "agent_start" && cur != nil && cur.hasSeenEvent(ev.Seq) {
			return
		}
		if ev.Type != "agent_start" || (cur != nil && !cur.done() && !(cur.promptReservation && !cur.renderable.Load())) {
			break
		}
		if cur != nil && cur.sessionDeleted() {
			return
		}
		previous := cur
		st := newTurnState()
		st.renderable.Store(true)
		if !th.cur.CompareAndSwap(previous, st) {
			continue
		}
		// The prompt can cross into its submitted phase while this callback is
		// replacing the preparation reservation. If it did, restore that state
		// and let the prompt own this agent_start.
		if previous != nil && !previous.done() && previous.promptReservation && previous.renderable.Load() {
			if th.cur.CompareAndSwap(st, previous) {
				cur = previous
				break
			}
			continue
		}
		if epoch != th.sessionEpoch.Load() || th.sessionChanging.Load() {
			th.cur.CompareAndSwap(st, nil)
			st.finish()
			return
		}
		cur = st
		th.log.Info("the session started a turn without a Slack prompt; capturing its reply")
		go th.renderObservedTurn(st, client)
		break
	}
	if epoch != th.sessionEpoch.Load() || th.sessionChanging.Load() {
		return
	}
	cur = th.cur.Load()
	if ev.Type == "gw_session_state" {
		if state, err := ev.SessionState(); err == nil && state.State == protocol.SessionStateDeleted {
			if cur != nil {
				// Deletion belongs to the thread even before its next prompt. Keep
				// it on the turn for the turn path to persist after the read loop
				// has returned; the gateway callback must not write the store.
				cur.deleted.Store(true)
				cur.finishOpenTasks()
				cur.markDone()
				return
			}
			// An idle connection still owns a durable binding. Revoke it away
			// from the gateway read goroutine, which must never block on I/O.
			go th.forgetSessionForPath(context.Background(), sessionPath)
			return
		}
	}
	if cur == nil {
		// Text and lifecycle events alone do not establish an unsolicited
		// response; agent_start above is the boundary for a live wake.
		if shouldLogGatewayEvent(ev) {
			th.log.Debug("gateway event outside a turn", "type", ev.Type)
		}
		return
	}
	if !cur.renderable.Load() {
		if shouldLogGatewayEvent(ev) {
			th.log.Debug("gateway event before the prompt; dropping it", "type", ev.Type)
		}
		return
	}
	if shouldLogGatewayEvent(ev) {
		th.log.Debug("gateway event", "type", ev.Type)
	}
	if !cur.feed(ev, th.log) {
		return
	}
	if request, ok := ev.UIRequest(); ok && request.Blocking {
		if !cur.promptReservation {
			// A session may also be driven by another client (for example pilish).
			// Its dialog is not ours to cancel or route into Slack.
			th.log.Debug("not routing a blocking dialog from a turn without a Slack requester", "method", request.Method)
			return
		}
		go th.presentApproval(client, sessionPath, ev.Seq, cur.requesterUserID, ApprovalRequest{
			ID: request.ID, Method: request.Method, Title: request.Title, Message: request.Message,
			Options: request.Options, Placeholder: request.Placeholder, Prefill: request.Prefill,
		}, request.TimeoutMS)
	}
}

// shouldLogGatewayEvent omits high-volume stream fragments and fire-and-forget
// extension UI requests; their useful diagnostics are logged separately.
func shouldLogGatewayEvent(ev gwclient.Event) bool {
	return ev.Type != "message_update" && ev.Type != "extension_ui_request"
}

// flush renders accumulated text until the turn ends. It creates the reply on
// the first visible text, coalesces subsequent updates on a ticker, and flushes
// on exit. The returned function is safe to call more than once.
func (th *thread) flush(ctx context.Context, st *turnState, r Renderer) func() {
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		startAttempted := false
		started := false

		// render sends whatever text has accumulated. It is called as soon as
		// the first text arrives, periodically thereafter, and on the way out.
		// Starting here (rather than when the model starts thinking) keeps an
		// empty reply out of the conversation until there is something to show.
		render := func(exiting bool) {
			if !st.hasPending() {
				return
			}
			renderCtx := ctx
			if exiting || ctx.Err() != nil {
				// loopCtx is already canceled here, and on shutdown so is ctx.
				// The last render gets its own budget instead of being
				// abandoned by the cancellation that triggered it.
				var cancelRender context.CancelFunc
				renderCtx, cancelRender = context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancelRender()
			}
			if tasks := st.takeTaskUpdates(); len(tasks) > 0 {
				if reporter, ok := r.(TaskProgressReporter); ok {
					if err := reporter.UpdateTasks(renderCtx, tasks); err != nil {
						th.log.Warn("cannot update task progress", "thread", th.key, "tasks", len(tasks), "error", err)
					}
					th.noteProgress(renderCtx, r)
				}
			}
			batch := st.takeRenderBatch()
			for _, segment := range batch.segments {
				if segment.text != "" {
					if !started && !startAttempted {
						startAttempted = true
						if err := r.Start(renderCtx); err != nil {
							// Keep the text in the renderer even without a reply
							// handle, so EndSegment, Finish or Fail can present it.
							th.log.Warn("cannot start the reply", "error", err)
						} else {
							started = true
							th.noteProgress(renderCtx, r)
						}
					}
					if err := r.Delta(renderCtx, segment.text); err != nil {
						th.log.Warn("cannot update the reply", "error", err)
					}
					// A renderer may rotate its native stream while rendering
					// text. The handle is the durable restart target.
					th.noteProgress(renderCtx, r)
				}
				if segment.end {
					// A textless boundary closes a message whose text was
					// flushed in an earlier tick.
					if err := r.EndSegment(renderCtx); err != nil {
						th.log.Warn("cannot finish the reply segment", "error", err)
						th.noteProgress(renderCtx, r)
					} else {
						// The message is terminal; a crash now must not mark it
						// as an interrupted reply.
						th.clearProgress(renderCtx)
					}
					started = false
					startAttempted = false
				}
			}
		}

		ticker := time.NewTicker(time.Duration(th.b.cfg.Render.FlushMS) * time.Millisecond)
		firstTextCh := st.firstTextCh
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				render(true)
				return
			case <-st.doneCh:
				render(true)
				return
			case <-firstTextCh:
				firstTextCh = nil
				render(false)
			case <-st.taskCh:
				render(false)
			case <-ticker.C:
				if ticker, ok := r.(TurnTicker); ok {
					// Maintenance (such as rotating a native stream before its
					// platform closes it) gets its own bounded budget so a slow
					// API call cannot hold up the text waiting to be rendered.
					tickCtx, cancelTick := context.WithTimeout(loopCtx, renderTickTimeout)
					err := ticker.Tick(tickCtx)
					cancelTick()
					if err != nil {
						th.log.Warn("cannot refresh the turn's Slack UI while it runs",
							"thread", th.key, "error", err)
					}
					// Rotation happens on this cadence, without any text or task
					// update to trigger the other noteProgress calls.
					th.noteProgress(loopCtx, r)
				}
				render(false)
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}
