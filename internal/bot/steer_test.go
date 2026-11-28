package bot

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tigersoldier/pi-gateway/gwclient"
	"github.com/tigersoldier/pi-gateway/protocol"

	"github.com/tigersoldier/pi-chat/internal/store"
)

// recordingGateway answers the steer command and records its text, so a test
// can tell the running turn's steer apart from a queued prompt.
type recordingGateway struct {
	mu          sync.Mutex
	steers      []string
	disposition string
	failSteer   bool
}

func (g *recordingGateway) steered() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.steers...)
}

func startRecordingGateway(t *testing.T, th *thread, disposition string, failSteer bool) *recordingGateway {
	t.Helper()
	recorder := &recordingGateway{disposition: disposition, failSteer: failSteer}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		enc, dec := json.NewEncoder(conn), json.NewDecoder(bufio.NewReader(conn))
		var hello json.RawMessage
		if dec.Decode(&hello) != nil {
			return
		}
		_ = enc.Encode(protocol.Welcome{Type: "gw_welcome", Protocol: protocol.Version,
			ClientID: "steer-test", Concurrency: "queue",
			Session: &protocol.SessionRef{Path: "/test-session.jsonl"}})
		for {
			var raw json.RawMessage
			if dec.Decode(&raw) != nil {
				return
			}
			var command struct{ Type, ID, Message string }
			_ = json.Unmarshal(raw, &command)
			data := map[string]any{}
			success := true
			switch command.Type {
			case "steer":
				recorder.mu.Lock()
				recorder.steers = append(recorder.steers, command.Message)
				disposition, fail := recorder.disposition, recorder.failSteer
				recorder.mu.Unlock()
				if fail {
					success = false
				} else {
					data["disposition"] = disposition
				}
			case "get_state":
				data["isStreaming"] = true
			case "get_last_assistant_text":
				data["text"] = ""
			}
			response := map[string]any{
				"type": "response", "id": command.ID, "command": command.Type, "success": success,
			}
			if success {
				response["data"] = data
			} else {
				response["error"] = "steer failed"
			}
			_ = enc.Encode(response)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	client, err := gwclient.Dial(ctx, gwclient.Config{
		Addr: ln.Addr().String(), Token: "test", OnEvent: th.onEvent,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(); <-done })
	th.client = client
	return recorder
}

// steerTestThread registers a thread with a session and, when running is true,
// publishes a prompt turn owned by requester.
func steerTestThread(t *testing.T, b *Bot, requester string, running bool) (*thread, *turnState) {
	t.Helper()
	thread := Thread{Workspace: "T1", Channel: "C1", ThreadTS: "1700000000.000100"}
	th, err := b.threadFor(thread)
	if err != nil {
		t.Fatalf("threadFor: %v", err)
	}
	th.update(func(row *store.ThreadRow) {
		row.SessionPath = "/test-session.jsonl"
		row.State = store.StateWarm
	})
	if !running {
		return th, nil
	}
	st := newPromptTurnState()
	st.renderable.Store(true)
	st.requesterUserID = requester
	th.cur.Store(st)
	return th, st
}

func steerCommand(userID, text string) Command {
	c := commandRequest("1700000000.000100", text)
	c.UserID = userID
	c.TS = "1700000000.000200"
	return c
}

func TestSteerSendsTextToTheRunningTurn(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, st := steerTestThread(t, b, "U1", true)
	gateway := startRecordingGateway(t, th, "queued", false)

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer focus on the failing tests"))

	waitFor(t, "the steering answer", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 1 || got[0] != "focus on the failing tests" {
		t.Fatalf("steered texts = %q, want the command's text", got)
	}
	if st.steersAccepted() != 1 {
		t.Errorf("accepted steers = %d, want 1", st.steersAccepted())
	}
	if steered := platform.steeredRequests(); len(steered) != 1 || steered[0].TS != "1700000000.000200" {
		t.Errorf("steering reactions = %+v, want the command's message", steered)
	}
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "steer") {
		t.Errorf("the answer does not describe the steer: %q", text)
	}
}

func TestSteerRefusesAnotherRequestersTurn(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, _ := steerTestThread(t, b, "U2", true)
	gateway := startRecordingGateway(t, th, "queued", false)

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer do something else"))

	waitFor(t, "the refusal", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 0 {
		t.Fatalf("steered texts = %q, want none from a non-requester", got)
	}
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "another person") {
		t.Errorf("the refusal does not explain ownership: %q", text)
	}
}

func TestSteerWithoutARunningTurnBecomesAPrompt(t *testing.T) {
	b, platform, _ := newTestBot(t)
	steerTestThread(t, b, "U1", false)

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer check the logs"))

	waitFor(t, "the normal prompt", func() bool { return platform.startedTurns() == 1 })
	waitFor(t, "the notice", func() bool { return len(platform.postedNotices()) == 1 })
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "normal prompt") {
		t.Errorf("the notice does not explain the fallback: %q", text)
	}
	turns := platform.postedTurns()
	if turns[0].Text != "check the logs" {
		t.Errorf("prompt text = %q, want the steering text", turns[0].Text)
	}
}

func TestSteerStopsAtThePerTurnCap(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, st := steerTestThread(t, b, "U1", true)
	gateway := startRecordingGateway(t, th, "queued", false)
	for range maxSteersPerTurn {
		if !st.beginSteer() {
			t.Fatal("could not reserve the test's steer slots")
		}
	}

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer one more time"))

	waitFor(t, "the cap refusal", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 0 {
		t.Fatalf("steered texts = %q, want none past the cap", got)
	}
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "3 steering messages") {
		t.Errorf("the refusal does not name the cap: %q", text)
	}
}

func TestBareSteerPromotesTheOldestQueuedPrompt(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, st := steerTestThread(t, b, "U1", true)
	gateway := startRecordingGateway(t, th, "queued", false)
	first := th.registerPending(Message{Thread: th.t, UserID: "U1", TS: "1700000000.000300", Text: "first", Mentioned: true})
	second := th.registerPending(Message{Thread: th.t, UserID: "U1", TS: "1700000000.000301", Text: "second", Mentioned: true})

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer"))

	waitFor(t, "the promotion", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 1 || got[0] != "first" {
		t.Fatalf("steered texts = %q, want the oldest queued text", got)
	}
	if steered := platform.steeredRequests(); len(steered) != 1 || steered[0].TS != "1700000000.000300" {
		t.Errorf("steering reactions = %+v, want the promoted message", steered)
	}
	if st.steersAccepted() != 1 {
		t.Errorf("accepted steers = %d, want 1", st.steersAccepted())
	}
	if th.claimPending(first) {
		t.Error("the promoted prompt may still run as its own turn")
	}
	if !th.claimPending(second) {
		t.Error("the prompt behind the promoted one must remain queued")
	}
}

func TestBareSteerReturnsThePromptToTheQueueWhenTheGatewayRefuses(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, _ := steerTestThread(t, b, "U1", true)
	startRecordingGateway(t, th, "queued", true)
	queued := th.registerPending(Message{Thread: th.t, UserID: "U1", TS: "1700000000.000300", Text: "keep me", Mentioned: true})

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer"))

	waitFor(t, "the failure answer", func() bool { return len(platform.postedNotices()) == 1 })
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "stays queued") {
		t.Errorf("the answer does not explain the rollback: %q", text)
	}
	if !th.claimPending(queued) {
		t.Error("a refused promotion must leave the prompt able to run")
	}
}

func TestBareSteerRequiresNoEarlierSteer(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, st := steerTestThread(t, b, "U1", true)
	gateway := startRecordingGateway(t, th, "queued", false)
	if !st.beginSteer() {
		t.Fatal("could not reserve the steer slot")
	}
	queued := th.registerPending(Message{Thread: th.t, UserID: "U1", TS: "1700000000.000300", Text: "later", Mentioned: true})

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer"))

	waitFor(t, "the refusal", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 0 {
		t.Fatalf("steered texts = %q, want none", got)
	}
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "already has a steering message") {
		t.Errorf("the refusal does not explain the one-steer guard: %q", text)
	}
	if !th.claimPending(queued) {
		t.Error("a refused promotion must leave the prompt queued")
	}
}

func TestBareSteerRefusesAfterThePromptStartedItsOwnTurn(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, _ := steerTestThread(t, b, "U1", true)
	gateway := startRecordingGateway(t, th, "queued", false)
	queued := th.registerPending(Message{Thread: th.t, UserID: "U1", TS: "1700000000.000300", Text: "already going", Mentioned: true})
	if !th.claimPending(queued) {
		t.Fatal("could not mark the prompt started")
	}

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer"))

	waitFor(t, "the refusal", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 0 {
		t.Fatalf("steered texts = %q, want none", got)
	}
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "just started its own turn") {
		t.Errorf("the refusal does not explain the race: %q", text)
	}
}

func TestBareSteerDoesNotPromoteSomebodyElsesPrompt(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, _ := steerTestThread(t, b, "U1", true)
	gateway := startRecordingGateway(t, th, "queued", false)
	other := th.registerPending(Message{Thread: th.t, UserID: "U2", TS: "1700000000.000300", Text: "not yours", Mentioned: true})

	b.HandleCommand(context.Background(), steerCommand("U1", "/steer"))

	waitFor(t, "the refusal", func() bool { return len(platform.postedNotices()) == 1 })
	if got := gateway.steered(); len(got) != 0 {
		t.Fatalf("steered texts = %q, want none", got)
	}
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "not yours") {
		t.Errorf("the refusal does not explain ownership: %q", text)
	}
	if !th.claimPending(other) {
		t.Error("somebody else's queued prompt must keep its turn")
	}
}

func TestClaimPendingWaitsForAnInFlightPromotion(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		name := "accepted"
		if !accepted {
			name = "refused"
		}
		t.Run(name, func(t *testing.T) {
			th := &thread{}
			p := th.registerPending(Message{UserID: "U1", Text: "text"})
			if promoted, _, _ := th.promotePending("U1"); promoted != p {
				t.Fatal("promotePending did not claim the queued prompt")
			}
			result := make(chan bool, 1)
			go func() { result <- th.claimPending(p) }()
			select {
			case <-result:
				t.Fatal("claimPending returned before the promotion resolved")
			case <-time.After(20 * time.Millisecond):
			}
			th.resolvePromotion(p, accepted)
			select {
			case got := <-result:
				if got != !accepted {
					t.Fatalf("claimPending after promotion accepted=%v = %v", accepted, got)
				}
			case <-time.After(time.Second):
				t.Fatal("claimPending did not wake after the promotion resolved")
			}
		})
	}
}

func TestPromotionAcceptedSurvivesTheAdmissionDeadline(t *testing.T) {
	th := &thread{}
	p := th.registerPending(Message{UserID: "U1", Text: "text"})
	if th.promotionAccepted(p) {
		t.Fatal("an unpromoted request counted as accepted")
	}
	if promoted, _, _ := th.promotePending("U1"); promoted != p {
		t.Fatal("promotePending did not claim the queued prompt")
	}
	result := make(chan bool, 1)
	go func() { result <- th.promotionAccepted(p) }()
	select {
	case <-result:
		t.Fatal("promotionAccepted returned before the promotion resolved")
	case <-time.After(20 * time.Millisecond):
	}
	th.resolvePromotion(p, true)
	select {
	case got := <-result:
		if !got {
			t.Fatal("a completed promotion was not reported as accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("promotionAccepted did not wake after the promotion resolved")
	}
}

func TestQueueUpdatesDecideWhichSteersAnAbortCanDestroy(t *testing.T) {
	st := newPromptTurnState()
	m := Message{TS: "1.2", Text: "do X"}
	if !st.beginSteer() {
		t.Fatal("could not reserve the steer slot")
	}
	st.recordSteer(m, "do X", false)
	if got := st.discardedSteers(); len(got) != 0 {
		t.Fatalf("pending before pi reported the queue = %+v, want none", got)
	}
	st.recordSteeringQueue([]string{"do X"})
	if got := st.discardedSteers(); len(got) != 1 || got[0].text != "do X" {
		t.Fatalf("pending after pi queued it = %+v, want do X", got)
	}
	st.recordSteeringQueue(nil)
	if got := st.discardedSteers(); len(got) != 0 {
		t.Fatalf("pending after the queue drained = %+v, want none", got)
	}
}

func TestConsumedSteerShowsInTheRunningProgress(t *testing.T) {
	st := newPromptTurnState()
	st.markWork()
	if !st.beginSteer() {
		t.Fatal("could not reserve the steer slot")
	}
	st.recordSteer(Message{TS: "1.2", Text: "do X"}, "do X", false)
	st.recordSteeringQueue([]string{"do X"})
	_ = st.takeTaskUpdates()

	st.recordSteeringQueue(nil)

	found := false
	for _, update := range st.takeTaskUpdates() {
		if update.ID == turnProgressTaskID && update.Title == steerProgressTitle {
			found = true
		}
	}
	if !found {
		t.Fatalf("the consumed steer did not update the running progress")
	}
}

func TestRequeueAbortedSteersStartsAPromptAndRestoresTheQueueMarker(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, _ := steerTestThread(t, b, "U1", false)
	delivery := steerDelivery{
		m:    Message{Thread: th.t, UserID: "U1", TS: "1700000000.000200", Mentioned: true},
		text: "do X",
	}

	b.requeueAbortedSteers(context.Background(), th, []steerDelivery{delivery})

	waitFor(t, "the requeued prompt", func() bool { return platform.startedTurns() == 1 })
	waitFor(t, "the queue marker", func() bool { return len(platform.queuedSteers()) == 1 })
	if got := platform.queuedSteers(); got[0].TS != delivery.m.TS {
		t.Errorf("queued marker message = %+v, want the steering message", got[0])
	}
	if got := platform.postedTurns(); got[0].Text != "do X" {
		t.Errorf("requeued prompt text = %q, want do X", got[0].Text)
	}
}

func TestAbortReturnsPendingSteerToTheQueue(t *testing.T) {
	b, platform, _ := newTestBot(t)
	th, st := steerTestThread(t, b, "U1", true)
	startRecordingGateway(t, th, "queued", false)
	if !st.beginSteer() {
		t.Fatal("could not reserve the steer slot")
	}
	steered := Message{Thread: th.t, UserID: "U1", TS: "1700000000.000200", Mentioned: true}
	st.recordSteer(steered, "do X", false)
	st.recordSteeringQueue([]string{"do X"})

	b.HandleCommand(context.Background(), commandRequest(th.t.ThreadTS, "/abort"))

	waitFor(t, "the abort answer", func() bool { return len(platform.postedNotices()) == 1 })
	if text := platform.postedNotices()[0].Text; !strings.Contains(text, "put back in the queue") {
		t.Errorf("the abort answer does not mention the pending steer: %q", text)
	}
	waitFor(t, "the queue marker", func() bool { return len(platform.queuedSteers()) == 1 })
	if got := platform.queuedSteers()[0]; got.TS != steered.TS {
		t.Errorf("requeued steer = %+v, want the steering message", got)
	}
	waitFor(t, "the requeued prompt", func() bool { return platform.startedTurns() == 1 })
	if got := platform.postedTurns()[0]; got.Text != "do X" {
		t.Errorf("requeued prompt text = %q, want do X", got.Text)
	}
}

func TestThreadHelpExplainsSteering(t *testing.T) {
	b, platform, _ := newTestBot(t)

	b.HandleCommand(context.Background(), commandRequest("1700000000.000100", "/help"))

	waitFor(t, "the help answer", func() bool { return len(platform.postedNotices()) == 1 })
	text := platform.postedNotices()[0].Text
	if !strings.Contains(text, "`@pi /steer [text]`") {
		t.Errorf("the help does not list /steer:\n%s", text)
	}
	if !strings.Contains(text, "oldest queued prompt") || !strings.Contains(text, "puts still-pending steers back") {
		t.Errorf("the help does not explain promotion and abort:\n%s", text)
	}
}
