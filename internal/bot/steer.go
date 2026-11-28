package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/tigersoldier/pi-gateway/gwclient"
)

// maxSteersPerTurn bounds what one requester can inject into a running turn.
// A steer is text the model has to read before its next call, so a shared
// thread must not be able to grow the turn without limit.
const maxSteersPerTurn = 3

// steerTimeout bounds the gateway call that forwards a steer. It is the same
// budget as the other command-path gateway calls.
const steerTimeout = gatewayTimeout

// pendingPromptState is the lifecycle of an addressed text waiting for its
// thread's turn slot. It is guarded by thread.pendingMu.
type pendingPromptState uint8

const (
	pendingWaiting pendingPromptState = iota
	pendingPromoted
	pendingStarted
)

// pendingPrompt is one addressed request that has not acquired its thread's
// turn yet. A bare /steer claims it: the text is forwarded to the running turn
// and the waiting request must not also run as the next turn.
type pendingPrompt struct {
	m     Message
	state pendingPromptState
	// done closes when an in-flight promotion resolves. A waiter that observes
	// pendingPromoted waits on it before deciding whether the steer was
	// accepted (do not run) or failed (run as the next turn).
	done chan struct{}
}

// registerPending makes a request visible to the promotion path before it
// starts waiting for the thread's turn.
func (th *thread) registerPending(m Message) *pendingPrompt {
	p := &pendingPrompt{m: m, done: make(chan struct{})}
	th.pendingMu.Lock()
	th.pending = append(th.pending, p)
	th.pendingMu.Unlock()
	return p
}

func (th *thread) removePending(p *pendingPrompt) {
	th.pendingMu.Lock()
	for i, candidate := range th.pending {
		if candidate == p {
			th.pending = append(th.pending[:i], th.pending[i+1:]...)
			break
		}
	}
	th.pendingMu.Unlock()
}

// pendingPromoted reports whether a promotion has claimed this request. The
// queue marker is written only when it has not, so a promotion that lands first
// does not leave both a queue and a steer marker on the same message.
func (th *thread) pendingPromoted(p *pendingPrompt) bool {
	th.pendingMu.Lock()
	defer th.pendingMu.Unlock()
	return p.state == pendingPromoted
}

// claimPending reports whether this request may still run as its own turn. A
// promotion that already succeeded means its text went to the running turn, so
// the reservation is dropped instead of prompted a second time.
func (th *thread) claimPending(p *pendingPrompt) bool {
	for {
		th.pendingMu.Lock()
		state, done := p.state, p.done
		th.pendingMu.Unlock()

		switch state {
		case pendingWaiting:
			th.pendingMu.Lock()
			if p.state == pendingWaiting {
				p.state = pendingStarted
				th.pendingMu.Unlock()
				return true
			}
			th.pendingMu.Unlock()
		case pendingPromoted:
			<-done
			th.pendingMu.Lock()
			accepted := p.state == pendingPromoted
			th.pendingMu.Unlock()
			if accepted {
				return false
			}
		case pendingStarted:
			return false
		}
	}
}

// promotionAccepted reports whether this request's text was sent to the running
// turn while the caller was deciding whether to answer a refusal. A request
// that lost the admission race to a promotion must not also report a failure.
func (th *thread) promotionAccepted(p *pendingPrompt) bool {
	th.pendingMu.Lock()
	state, done := p.state, p.done
	th.pendingMu.Unlock()
	if state != pendingPromoted {
		return false
	}
	<-done
	th.pendingMu.Lock()
	accepted := p.state == pendingPromoted
	th.pendingMu.Unlock()
	return accepted
}

// promotePending marks the caller's oldest waiting text as promoted. started
// reports that a text of theirs has already begun its own turn; othersQueued
// that something is waiting, but not theirs.
func (th *thread) promotePending(userID string) (p *pendingPrompt, started, othersQueued bool) {
	th.pendingMu.Lock()
	defer th.pendingMu.Unlock()
	for _, candidate := range th.pending {
		if candidate.m.UserID != userID {
			if candidate.state == pendingWaiting {
				othersQueued = true
			}
			continue
		}
		switch candidate.state {
		case pendingWaiting:
			if p == nil && strings.TrimSpace(candidate.m.Text) != "" {
				p = candidate
			}
		case pendingStarted:
			started = true
		}
	}
	if p != nil {
		p.state = pendingPromoted
		p.done = make(chan struct{})
	}
	return p, started, othersQueued
}

// resolvePromotion finishes a promotion attempt. On failure the waiting request
// is released to run as its own turn; on success it stays retired.
func (th *thread) resolvePromotion(p *pendingPrompt, accepted bool) {
	th.pendingMu.Lock()
	if accepted {
		p.state = pendingPromoted
	} else {
		p.state = pendingWaiting
	}
	close(p.done)
	th.pendingMu.Unlock()
}

// steerDelivery is text accepted by pi as a steer, kept only while it may still
// be withdrawn by an abort.
type steerDelivery struct {
	m          Message
	text       string
	seenQueued bool
}

// beginSteer reserves one of the turn's steer slots. The caller cancels the
// reservation when the gateway refuses the steer.
func (s *turnState) beginSteer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerCount >= maxSteersPerTurn {
		return false
	}
	s.steerCount++
	return true
}

// beginBareSteer reserves the turn's one bare-promotion slot. already reports
// that another steering message exists, which is a different refusal from the
// cap.
func (s *turnState) beginBareSteer() (ok, already bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerCount >= maxSteersPerTurn {
		return false, false
	}
	if s.bareSteer || s.steerCount > 0 {
		return false, true
	}
	s.bareSteer = true
	s.steerCount++
	return true, false
}

func (s *turnState) cancelSteer() {
	s.mu.Lock()
	if s.steerCount > 0 {
		s.steerCount--
	}
	s.bareSteer = false
	s.mu.Unlock()
}

func (s *turnState) steersAccepted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steerCount
}

// recordSteer remembers an accepted steer. A handled steer was consumed by an
// input handler and never joins pi's queue, so only queued ones are candidates
// for returning to the thread after an abort.
func (s *turnState) recordSteer(m Message, text string, handled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if handled {
		return
	}
	seen := false
	for _, queued := range s.lastSteering {
		if queued == text {
			seen = true
			break
		}
	}
	s.pendingSteers = append(s.pendingSteers, steerDelivery{m: m, text: text, seenQueued: seen})
}

// steerProgressTitle is shown in the rolling task card when pi reports that a
// queued steer was consumed. The next tool start replaces it with that tool's
// safe title, so it is a transient marker rather than a plan step.
const steerProgressTitle = "Applying steering input"

// recordSteeringQueue applies pi's complete steering queue. A text that was
// queued and is now absent was consumed by the agent loop; a text that was
// accepted after a completed turn stays here until the next run drains it.
func (s *turnState) recordSteeringQueue(steering []string) {
	s.mu.Lock()
	counts := make(map[string]int, len(steering))
	for _, text := range steering {
		counts[text]++
	}
	applied := false
	kept := s.pendingSteers[:0]
	for _, delivery := range s.pendingSteers {
		if counts[delivery.text] > 0 {
			counts[delivery.text]--
			delivery.seenQueued = true
			kept = append(kept, delivery)
			continue
		}
		if delivery.seenQueued {
			// It left the queue without an abort: the agent loop took it.
			applied = true
			continue
		}
		kept = append(kept, delivery)
	}
	s.pendingSteers = kept
	s.lastSteering = append(s.lastSteering[:0], steering...)
	if applied && !s.eventDone {
		update := TaskProgress{ID: turnProgressTaskID, Title: steerProgressTitle, Status: TaskInProgress}
		s.activeTasks[turnProgressTaskID] = update
		s.queueProgressUpdateLocked(update)
	}
	s.mu.Unlock()
	if applied {
		s.signalTaskUpdate()
	}
}

// discardedSteers returns the accepted steers that pi's last report still had
// queued. They are the ones an abort can destroy before the model reads them.
func (s *turnState) discardedSteers() []steerDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []steerDelivery
	for _, delivery := range s.pendingSteers {
		if delivery.seenQueued {
			out = append(out, delivery)
		}
	}
	return out
}

// cmdSteer answers @pi /steer: with text, direct the running turn; without
// text, turn the caller's oldest queued prompt into that steer (DESIGN.md §5).
func (b *Bot) cmdSteer(ctx context.Context, r request, arg string) error {
	th, ok := b.tracked(*r.thread)
	if !ok {
		b.answer(ctx, r, "This thread has no session yet — send me a prompt first.")
		return nil
	}
	text := strings.TrimSpace(arg)
	cur := th.cur.Load()

	if text == "" {
		b.promoteQueuedSteer(ctx, r, th, cur)
		return nil
	}
	if !steerable(cur) {
		// No turn is running any more: the message is an ordinary prompt.
		b.answer(ctx, r, "No turn is running here, so I sent that as a normal prompt.")
		b.startTurn(ctx, th, steerPrompt(r, text))
		return nil
	}
	if cur.requesterUserID != r.userID {
		b.answer(ctx, r, "That turn was started by another person, so only they can steer it.")
		return nil
	}
	if !cur.beginSteer() {
		b.answer(ctx, r, fmt.Sprintf("This turn already has %d steering messages. Wait for it to finish, or stop it with `%sabort`.", maxSteersPerTurn, threadForm))
		return nil
	}
	m := steerPrompt(r, text)
	if err := b.steer(ctx, th, cur, m, text); err != nil {
		cur.cancelSteer()
		b.log.Warn("cannot send a steer", "thread", th.key, "error", err)
		b.answer(ctx, r, "I could not send that steer; the turn may have just finished.")
		return nil
	}
	b.markSteered(ctx, m)
	b.answer(ctx, r, "⚡ Sent as a steer to the running turn.")
	return nil
}

// promoteQueuedSteer handles a bare /steer: the caller's oldest still-waiting
// message becomes this turn's steer.
func (b *Bot) promoteQueuedSteer(ctx context.Context, r request, th *thread, cur *turnState) {
	if !steerable(cur) {
		b.answer(ctx, r, "No turn is running here, so there is nothing to steer.")
		return
	}
	if cur.requesterUserID != r.userID {
		b.answer(ctx, r, "That turn was started by another person, so only they can steer it.")
		return
	}
	if ok, already := cur.beginBareSteer(); !ok {
		if already {
			b.answer(ctx, r, fmt.Sprintf("This turn already has a steering message. Use `%ssteer <text>` to send another, or wait for it to finish.", threadForm))
		} else {
			b.answer(ctx, r, fmt.Sprintf("This turn already has %d steering messages. Wait for it to finish, or stop it with `%sabort`.", maxSteersPerTurn, threadForm))
		}
		return
	}
	p, started, othersQueued := th.promotePending(r.userID)
	if p == nil {
		cur.cancelSteer()
		switch {
		case started:
			b.answer(ctx, r, "That queued message just started its own turn.")
		case othersQueued:
			b.answer(ctx, r, "The queued message is not yours, so I left it queued for its own turn.")
		default:
			b.answer(ctx, r, fmt.Sprintf("There is no queued message of yours to steer. Use `%ssteer <text>` to send one.", threadForm))
		}
		return
	}
	if err := b.steer(ctx, th, cur, p.m, p.m.Text); err != nil {
		cur.cancelSteer()
		th.resolvePromotion(p, false)
		b.log.Warn("cannot send a promoted steer", "thread", th.key, "error", err)
		b.answer(ctx, r, "I could not send that steer; your message stays queued.")
		return
	}
	th.resolvePromotion(p, true)
	b.markSteered(ctx, p.m)
	b.answer(ctx, r, "⚡ Steered your queued message into the running turn.")
}

// steer forwards text to the running turn and records whether pi queued it.
func (b *Bot) steer(ctx context.Context, th *thread, cur *turnState, m Message, text string) error {
	client := th.live()
	if client == nil || !th.bound(client) {
		return fmt.Errorf("the thread has no connection to its session")
	}
	callCtx, cancel := context.WithTimeout(ctx, steerTimeout)
	defer cancel()
	resp, err := client.Steer(callCtx, text)
	if err != nil {
		return err
	}
	handled := false
	if resp != nil {
		handled = steerDisposition(resp) == "handled"
	}
	cur.recordSteer(m, text, handled)
	return nil
}

// steerable reports whether a turn is still accepting steering input. The
// settled turn's renderer may linger, but pi will only hold a late steer for
// the next run, so the command treats it as idle instead.
func steerable(s *turnState) bool {
	return s != nil && !s.done()
}

func steerPrompt(r request, text string) Message {
	return Message{
		Thread:    *r.thread,
		UserID:    r.userID,
		Workspace: r.workspace,
		TS:        r.ts,
		Text:      text,
		Mentioned: true,
	}
}

func (b *Bot) markSteered(ctx context.Context, m Message) {
	reporter, ok := b.plat.(RequestSteerReporter)
	if !ok || !requestHasReaction(m) {
		return
	}
	reactionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestReactionTimeout)
	defer cancel()
	if err := reporter.MarkSteered(reactionCtx, m); err != nil {
		b.log.Warn("cannot mark the message steered", "channel", m.Thread.Channel, "ts", m.TS, "error", err)
	}
}

func (b *Bot) markSteerQueued(ctx context.Context, m Message) {
	reporter, ok := b.plat.(RequestSteerReporter)
	if !ok || !requestHasReaction(m) {
		return
	}
	reactionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestReactionTimeout)
	defer cancel()
	if err := reporter.MarkSteerQueued(reactionCtx, m); err != nil {
		b.log.Warn("cannot return the steering message to the queue", "channel", m.Thread.Channel, "ts", m.TS, "error", err)
	}
}

// requeueAbortedSteers returns text an abort destroyed to the thread as normal
// prompts. It runs after the abort resolved, so each one queues behind the
// cancelled turn like any other prompt.
func (b *Bot) requeueAbortedSteers(ctx context.Context, th *thread, steers []steerDelivery) {
	for _, delivery := range steers {
		m := delivery.m
		m.Text = delivery.text
		b.markSteerQueued(ctx, m)
		b.log.Info("returning a pending steer to the queue after an abort",
			"thread", th.key, "ts", m.TS)
		b.startTurn(context.WithoutCancel(ctx), th, m)
	}
}

// steerDisposition is kept for tests and diagnostics: the gateway's response
// says only whether pi queued or handled the text, not whether a model read it.
func steerDisposition(resp *gwclient.Response) string {
	if resp == nil {
		return ""
	}
	var data struct {
		Disposition string `json:"disposition"`
	}
	if err := resp.Decode(&data); err != nil {
		return ""
	}
	return data.Disposition
}
