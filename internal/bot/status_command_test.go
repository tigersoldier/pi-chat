package bot

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/tigersoldier/pi-gateway/gwclient"
	"github.com/tigersoldier/pi-gateway/protocol"

	"github.com/tigersoldier/pi-chat/internal/store"
)

// startStatusGateway serves get_state and get_session_stats on a thread's live
// connection. statsErr makes only the statistics call fail, so the status
// command's best-effort path is testable.
func startStatusGateway(t *testing.T, th *thread, state, stats json.RawMessage, statsErr bool) *gwclient.Client {
	t.Helper()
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
			ClientID: "status-test", Concurrency: "queue",
			Session: &protocol.SessionRef{Path: "/test-session.jsonl"}})
		for {
			var raw json.RawMessage
			if dec.Decode(&raw) != nil {
				return
			}
			var command struct{ Type, ID string }
			_ = json.Unmarshal(raw, &command)
			response := map[string]any{"type": "response", "id": command.ID, "command": command.Type}
			switch command.Type {
			case "get_state":
				response["success"] = true
				response["data"] = state
			case "get_session_stats":
				if statsErr {
					response["success"] = false
					response["error"] = "statistics unavailable"
				} else {
					response["success"] = true
					response["data"] = stats
				}
			default:
				response["success"] = true
				response["data"] = map[string]any{}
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
	return client
}

func statusThreadWithSession(t *testing.T, b *Bot, st *store.Store) *thread {
	t.Helper()
	thread := Thread{Workspace: "T1", Channel: "C1", ThreadTS: "1700000000.000100"}
	seedThread(t, st, store.ThreadRow{
		ThreadKey: thread.Key(), WorkspaceID: thread.Workspace, ChannelID: thread.Channel,
		ThreadTS: thread.ThreadTS, SessionName: "slack-t1-c1-1700000000-000100",
		SessionID: "abc", SessionPath: "/sessions/a.jsonl", Cwd: "/work/fix",
		State: store.StateWarm, LastActive: time.Now().Add(-5 * time.Minute),
	})
	th, ok := b.tracked(thread)
	if !ok {
		t.Fatal("the seeded thread did not load")
	}
	return th
}

func TestStatusThreadReportsModelThinkingCostAndContext(t *testing.T) {
	b, platform, st := newTestBot(t)
	th := statusThreadWithSession(t, b, st)
	startStatusGateway(t, th,
		json.RawMessage(`{"model":{"provider":"deepseek","id":"deepseek-chat"},"thinkingLevel":"high"}`),
		json.RawMessage(`{"cost":0.123,"contextUsage":{"tokens":60000,"contextWindow":200000,"percent":30}}`),
		false,
	)

	b.HandleCommand(context.Background(), commandRequest("1700000000.000100", "/status"))

	waitFor(t, "the status answer", func() bool { return len(platform.postedNotices()) == 1 })
	text := platform.postedNotices()[0].Text
	for _, want := range []string{
		"model: deepseek/deepseek-chat, thinking: high",
		"cost: $0.123",
		"context: 60,000 / 200,000 tokens (30.0%)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the status is missing %q:\n%s", want, text)
		}
	}
}

func TestStatusThreadReportsUnknownContextAfterCompaction(t *testing.T) {
	b, platform, st := newTestBot(t)
	th := statusThreadWithSession(t, b, st)
	startStatusGateway(t, th,
		json.RawMessage(`{"model":{"provider":"deepseek","id":"deepseek-chat"},"thinkingLevel":"high"}`),
		json.RawMessage(`{"cost":0.5,"contextUsage":{"tokens":null,"contextWindow":200000,"percent":null}}`),
		false,
	)

	b.HandleCommand(context.Background(), commandRequest("1700000000.000100", "/status"))

	waitFor(t, "the status answer", func() bool { return len(platform.postedNotices()) == 1 })
	text := platform.postedNotices()[0].Text
	for _, want := range []string{
		"cost: $0.500",
		"context: unknown / 200,000 tokens",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the status is missing %q:\n%s", want, text)
		}
	}
}

func TestStatusThreadReportsUnavailableContextWithoutContextUsage(t *testing.T) {
	b, platform, st := newTestBot(t)
	th := statusThreadWithSession(t, b, st)
	startStatusGateway(t, th,
		json.RawMessage(`{"model":{"provider":"deepseek","id":"deepseek-chat"},"thinkingLevel":"high"}`),
		json.RawMessage(`{"cost":0.5}`),
		false,
	)

	b.HandleCommand(context.Background(), commandRequest("1700000000.000100", "/status"))

	waitFor(t, "the status answer", func() bool { return len(platform.postedNotices()) == 1 })
	text := platform.postedNotices()[0].Text
	for _, want := range []string{"cost: $0.500", "context: unavailable"} {
		if !strings.Contains(text, want) {
			t.Errorf("the status is missing %q:\n%s", want, text)
		}
	}
}

func TestStatusThreadStillAnswersWhenStatisticsFail(t *testing.T) {
	b, platform, st := newTestBot(t)
	th := statusThreadWithSession(t, b, st)
	startStatusGateway(t, th,
		json.RawMessage(`{"model":{"provider":"deepseek","id":"deepseek-chat"},"thinkingLevel":"high"}`),
		nil,
		true,
	)

	b.HandleCommand(context.Background(), commandRequest("1700000000.000100", "/status"))

	waitFor(t, "the status answer", func() bool { return len(platform.postedNotices()) == 1 })
	text := platform.postedNotices()[0].Text
	if !strings.Contains(text, "model: deepseek/deepseek-chat, thinking: high") {
		t.Errorf("a failed statistics call hid the session state:\n%s", text)
	}
	if strings.Contains(text, "cost:") || strings.Contains(text, "context:") {
		t.Errorf("a failed statistics call still rendered statistics:\n%s", text)
	}
}

func TestStatusThreadReadsStatisticsDuringATurnWithoutGetState(t *testing.T) {
	b, platform, st := newTestBot(t)
	th := statusThreadWithSession(t, b, st)
	startStatusGateway(t, th,
		json.RawMessage(`{"model":{"provider":"deepseek","id":"deepseek-chat"},"thinkingLevel":"high"}`),
		json.RawMessage(`{"cost":0.25,"contextUsage":{"tokens":50000,"contextWindow":200000,"percent":25}}`),
		false,
	)
	th.cur.Store(newPromptTurnState())

	b.HandleCommand(context.Background(), commandRequest("1700000000.000100", "/status"))

	waitFor(t, "the status answer", func() bool { return len(platform.postedNotices()) == 1 })
	text := platform.postedNotices()[0].Text
	for _, want := range []string{
		"a turn is running",
		"cost: $0.250",
		"context: 50,000 / 200,000 tokens (25.0%)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the status is missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "model:") {
		t.Errorf("status read get_state while a turn was running:\n%s", text)
	}
}

func TestFormatTokenCount(t *testing.T) {
	for _, test := range []struct {
		n    int64
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1,000"},
		{60000, "60,000"},
		{200000, "200,000"},
		{1000000, "1,000,000"},
		{-1500, "-1,500"},
	} {
		if got := formatTokenCount(test.n); got != test.want {
			t.Errorf("formatTokenCount(%d) = %q, want %q", test.n, got, test.want)
		}
	}
}
