package slack

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tigersoldier/pi-chat/internal/bot"
	"github.com/tigersoldier/pi-gateway/protocol"
)

// fakePlatform records what the mux sent it, so a routing test can assert on the
// destination instead of on an API call.
type fakePlatform struct {
	turns    []bot.Message
	notices  []bot.Notice
	opened   []string
	observed []bot.Said
	statuses []bot.Status
	prompts  []string
}

func (f *fakePlatform) StartTurn(_ context.Context, m bot.Message) (bot.Renderer, error) {
	f.turns = append(f.turns, m)
	return fakeRenderer{}, nil
}

func (f *fakePlatform) Post(_ context.Context, n bot.Notice) error {
	f.notices = append(f.notices, n)
	return nil
}

func (f *fakePlatform) OpenThread(_ context.Context, channel, text string) (bot.Thread, error) {
	f.opened = append(f.opened, channel)
	return bot.Thread{Workspace: "T1", Channel: channel, ThreadTS: "1.1"}, nil
}

// fakeRenderer is the do-nothing renderer every fake surface hands back.
type fakeRenderer struct{}

func (fakeRenderer) Start(context.Context) error          { return nil }
func (fakeRenderer) Delta(context.Context, string) error  { return nil }
func (fakeRenderer) EndSegment(context.Context) error     { return nil }
func (fakeRenderer) Finish(context.Context, string) error { return nil }
func (fakeRenderer) Fail(context.Context, error) error    { return nil }

// capablePlatform adds the optional capabilities the mux has to delegate.
type requestStartCall struct {
	message bot.Message
	queued  bool
}

type capablePlatform struct {
	fakePlatform
	acks            []bool
	queued          []bot.Message
	started         []requestStartCall
	completed       []bot.Message
	failed          []bot.Message
	imageReads      []string
	outboundUploads []string

	refreshInterval time.Duration
	recoveries      []string
}

func (c *capablePlatform) AcknowledgeRequest(_ context.Context, _ bot.Message, allowed bool) error {
	c.acks = append(c.acks, allowed)
	return nil
}

func (c *capablePlatform) QueueRequest(_ context.Context, m bot.Message) error {
	c.queued = append(c.queued, m)
	return nil
}

func (c *capablePlatform) StartRequest(_ context.Context, m bot.Message, queued bool) error {
	c.started = append(c.started, requestStartCall{message: m, queued: queued})
	return nil
}

func (c *capablePlatform) CompleteRequest(_ context.Context, m bot.Message) error {
	c.completed = append(c.completed, m)
	return nil
}

func (c *capablePlatform) FailRequest(_ context.Context, m bot.Message) error {
	c.failed = append(c.failed, m)
	return nil
}

func (c *capablePlatform) Conversation(_ context.Context, _ bot.Thread, _ string) ([]bot.Said, error) {
	return c.observed, nil
}

func (c *capablePlatform) SetStatus(_ context.Context, _ bot.Thread, s bot.Status) error {
	c.statuses = append(c.statuses, s)
	return nil
}

func (c *capablePlatform) SetSuggestedPrompts(_ context.Context, _, title string, _ []bot.Suggestion) error {
	c.prompts = append(c.prompts, title)
	return nil
}

func (c *capablePlatform) StatusRefreshInterval() time.Duration { return c.refreshInterval }

func (c *capablePlatform) RecoverInterruptedProgress(_ context.Context, t bot.Thread, ts string) error {
	c.recoveries = append(c.recoveries, t.Channel+":"+ts)
	return nil
}

func (c *capablePlatform) CanReadAttachment(string) bool { return true }

func (c *capablePlatform) OpenAttachment(_ context.Context, channel string, file bot.Attachment) (bot.AttachmentContent, error) {
	c.imageReads = append(c.imageReads, channel+":"+file.ID)
	img := protocol.NewImage([]byte(file.ID), "image/png")
	return bot.AttachmentContent{MIMEType: img.MIMEType, Image: &img}, nil
}

func (c *capablePlatform) UploadOutboundFiles(_ context.Context, t bot.Thread, files []bot.OutboundFile) error {
	c.outboundUploads = append(c.outboundUploads, t.Channel+":"+files[0].Name)
	return nil
}

// TestMuxRoutesByChannel is the whole rule: the configured self-DM channel goes
// to the self-DM surface, and every other channel goes to the app.
func TestMuxRoutesByChannel(t *testing.T) {
	ctx := context.Background()
	app := &fakePlatform{}
	dm := &fakePlatform{}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"D1": dm})

	if _, err := mux.StartTurn(ctx, bot.Message{Thread: bot.Thread{Channel: "D1", ThreadTS: "1.1"}}); err != nil {
		t.Fatalf("StartTurn in the self-DM: %v", err)
	}
	if _, err := mux.StartTurn(ctx, bot.Message{Thread: bot.Thread{Channel: "C9", ThreadTS: "2.2"}}); err != nil {
		t.Fatalf("StartTurn in a channel: %v", err)
	}
	// A notice that names only its thread still names its channel.
	if err := mux.Post(ctx, bot.Notice{Thread: &bot.Thread{Channel: "D1", ThreadTS: "1.1"}}); err != nil {
		t.Fatalf("Post into the self-DM thread: %v", err)
	}
	// A root notice names the channel directly.
	if err := mux.Post(ctx, bot.Notice{Channel: "C9"}); err != nil {
		t.Fatalf("Post into a channel root: %v", err)
	}
	if _, err := mux.OpenThread(ctx, "D1", "adopting"); err != nil {
		t.Fatalf("OpenThread in the self-DM: %v", err)
	}

	if len(dm.turns) != 1 || dm.turns[0].Thread.Channel != "D1" {
		t.Errorf("self-DM turns = %+v, want exactly the D1 message", dm.turns)
	}
	if len(dm.notices) != 1 || dm.notices[0].Thread.Channel != "D1" {
		t.Errorf("self-DM notices = %+v, want exactly the D1 notice", dm.notices)
	}
	if len(dm.opened) != 1 {
		t.Errorf("self-DM OpenThread calls = %v, want one", dm.opened)
	}
	if len(app.turns) != 1 || app.turns[0].Thread.Channel != "C9" {
		t.Errorf("app turns = %+v, want exactly the C9 message", app.turns)
	}
	if len(app.notices) != 1 || app.notices[0].Channel != "C9" {
		t.Errorf("app notices = %+v, want exactly the C9 notice", app.notices)
	}
}

func TestMuxRoutesRequestLifecycleByChannel(t *testing.T) {
	ctx := context.Background()
	app := &capablePlatform{}
	dm := &capablePlatform{}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"D1": dm})

	for _, tc := range []struct {
		channel  string
		platform *capablePlatform
	}{
		{channel: "D1", platform: dm},
		{channel: "C9", platform: app},
	} {
		message := bot.Message{Thread: bot.Thread{Channel: tc.channel, ThreadTS: "1.1"}, TS: "1.2"}
		if err := mux.QueueRequest(ctx, message); err != nil {
			t.Fatalf("QueueRequest(%s): %v", tc.channel, err)
		}
		if err := mux.StartRequest(ctx, message, true); err != nil {
			t.Fatalf("StartRequest(%s): %v", tc.channel, err)
		}
		if len(tc.platform.queued) != 1 || tc.platform.queued[0].TS != message.TS {
			t.Errorf("queued on %s = %+v, want the routed request", tc.channel, tc.platform.queued)
		}
		if len(tc.platform.started) != 1 || tc.platform.started[0].message.TS != message.TS || !tc.platform.started[0].queued {
			t.Errorf("started on %s = %+v, want the routed queued request", tc.channel, tc.platform.started)
		}
	}
	if len(app.queued) != 1 || len(app.started) != 1 || len(dm.queued) != 1 || len(dm.started) != 1 {
		t.Fatalf("request lifecycle routed incorrectly: app queued/started=%d/%d, dm=%d/%d",
			len(app.queued), len(app.started), len(dm.queued), len(dm.started))
	}
}

func TestMuxRoutesImageReadsByChannel(t *testing.T) {
	ctx := context.Background()
	app := &capablePlatform{}
	dm := &capablePlatform{}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"D1": dm})

	if _, err := mux.OpenAttachment(ctx, "D1", bot.Attachment{ID: "self"}); err != nil {
		t.Fatalf("OpenAttachment in the self-DM: %v", err)
	}
	if _, err := mux.OpenAttachment(ctx, "C9", bot.Attachment{ID: "app"}); err != nil {
		t.Fatalf("OpenAttachment in a channel: %v", err)
	}
	if !mux.CanReadAttachment("D1") || !mux.CanReadAttachment("C9") {
		t.Fatal("the mux should expose each capable route")
	}
	if len(dm.imageReads) != 1 || dm.imageReads[0] != "D1:self" {
		t.Errorf("self-DM image reads = %v, want [D1:self]", dm.imageReads)
	}
	if len(app.imageReads) != 1 || app.imageReads[0] != "C9:app" {
		t.Errorf("app image reads = %v, want [C9:app]", app.imageReads)
	}
}

func TestMuxRoutesOutboundUploadsByChannel(t *testing.T) {
	ctx := context.Background()
	app := &capablePlatform{}
	dm := &capablePlatform{}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"D1": dm})
	files := []bot.OutboundFile{{Name: "report.pdf"}}
	if err := mux.UploadOutboundFiles(ctx, bot.Thread{Channel: "D1"}, files); err != nil {
		t.Fatalf("upload in self-DM: %v", err)
	}
	if err := mux.UploadOutboundFiles(ctx, bot.Thread{Channel: "C9"}, files); err != nil {
		t.Fatalf("upload in channel: %v", err)
	}
	if len(dm.outboundUploads) != 1 || dm.outboundUploads[0] != "D1:report.pdf" ||
		len(app.outboundUploads) != 1 || app.outboundUploads[0] != "C9:report.pdf" {
		t.Fatalf("routed uploads = dm:%v app:%v", dm.outboundUploads, app.outboundUploads)
	}
	plain := NewMultiPlatform(discardLogger(), &fakePlatform{}, nil)
	if err := plain.UploadOutboundFiles(ctx, bot.Thread{Channel: "C9"}, files); err == nil {
		t.Fatal("a surface without outbound upload support must fail")
	}
}

// TestMuxWithoutADefaultRefusesAnUnknownChannel: with only the self-DM running,
// a call for any other channel is a bug in the wiring, not something to guess
// about.
func TestMuxWithoutADefaultRefusesAnUnknownChannel(t *testing.T) {
	ctx := context.Background()
	dm := &fakePlatform{}
	mux := NewMultiPlatform(discardLogger(), nil, map[string]bot.Platform{"D1": dm})

	_, err := mux.StartTurn(ctx, bot.Message{Thread: bot.Thread{Channel: "C9"}})
	if err == nil {
		t.Fatal("want an error for a channel no surface owns")
	}
	if !strings.Contains(err.Error(), "C9") {
		t.Errorf("the error should name the channel, got: %v", err)
	}
	if err := mux.Post(ctx, bot.Notice{Channel: "C9"}); err == nil {
		t.Error("Post must refuse an unowned channel too")
	}
}

// TestMuxCapabilitiesFollowTheSurface: the mux claims the optional interfaces on
// behalf of surfaces that have them, and reports the empty answer — not an error
// — for surfaces that do not. An empty conversation and no status are exactly
// what a surface without the interface would have given the core.
func TestMuxCapabilitiesFollowTheSurface(t *testing.T) {
	ctx := context.Background()
	app := &fakePlatform{}
	dm := &capablePlatform{}
	dm.observed = []bot.Said{{TS: "1.0", Text: "hello"}}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"D1": dm})

	message := bot.Message{Thread: bot.Thread{Channel: "D1", ThreadTS: "1.1"}, TS: "1.2"}
	if err := mux.AcknowledgeRequest(ctx, message, false); err != nil {
		t.Fatalf("AcknowledgeRequest on the capable surface: %v", err)
	}
	if len(dm.acks) != 1 || dm.acks[0] {
		t.Errorf("acknowledgements = %v, want one denied request", dm.acks)
	}
	if err := mux.CompleteRequest(ctx, message); err != nil {
		t.Fatalf("CompleteRequest on the capable surface: %v", err)
	}
	if len(dm.completed) != 1 || dm.completed[0].TS != message.TS {
		t.Errorf("completed messages = %+v, want the original request", dm.completed)
	}
	if err := mux.FailRequest(ctx, message); err != nil {
		t.Fatalf("FailRequest on the capable surface: %v", err)
	}
	if len(dm.failed) != 1 || dm.failed[0].TS != message.TS {
		t.Errorf("failed messages = %+v, want the original request", dm.failed)
	}
	if err := mux.FailRequest(ctx, bot.Message{Thread: bot.Thread{Channel: "C9"}}); err != nil {
		t.Errorf("FailRequest on a surface without the capability must be a no-op, got: %v", err)
	}
	if err := mux.CompleteRequest(ctx, bot.Message{Thread: bot.Thread{Channel: "C9"}}); err != nil {
		t.Errorf("CompleteRequest on a surface without the capability must be a no-op, got: %v", err)
	}
	if err := mux.AcknowledgeRequest(ctx, bot.Message{Thread: bot.Thread{Channel: "C9"}}, true); err != nil {
		t.Errorf("AcknowledgeRequest on a surface without the capability must be a no-op, got: %v", err)
	}
	if !mux.CanReadAttachment("D1") || mux.CanReadAttachment("C9") {
		t.Errorf("attachment support should follow the owning surface: D1=%t C9=%t", mux.CanReadAttachment("D1"), mux.CanReadAttachment("C9"))
	}
	if _, err := mux.OpenAttachment(ctx, "C9", bot.Attachment{ID: "F1"}); err == nil {
		t.Error("OpenAttachment on a surface without the capability must fail")
	}

	said, err := mux.Conversation(ctx, bot.Thread{Channel: "D1"}, "")
	if err != nil || len(said) != 1 {
		t.Fatalf("Conversation on the capable surface = (%+v, %v), want its own answer", said, err)
	}
	said, err = mux.Conversation(ctx, bot.Thread{Channel: "C9"}, "")
	if err != nil || said != nil {
		t.Fatalf("Conversation on a surface that cannot read threads = (%+v, %v), want (nil, nil)", said, err)
	}

	if err := mux.SetStatus(ctx, bot.Thread{Channel: "D1"}, bot.StatusBusy); err != nil {
		t.Fatalf("SetStatus on the capable surface: %v", err)
	}
	if len(dm.statuses) != 1 {
		t.Errorf("statuses = %v, want one", dm.statuses)
	}
	if err := mux.SetStatus(ctx, bot.Thread{Channel: "C9"}, bot.StatusBusy); err != nil {
		t.Fatalf("SetStatus on a surface that cannot show one must be a no-op, got: %v", err)
	}

	if err := mux.SetSuggestedPrompts(ctx, "D1", "try these", nil); err != nil {
		t.Fatalf("SetSuggestedPrompts on the capable surface: %v", err)
	}
	if len(dm.prompts) != 1 {
		t.Errorf("prompts = %v, want one", dm.prompts)
	}
	if err := mux.SetSuggestedPrompts(ctx, "C9", "try these", nil); err != nil {
		t.Errorf("SetSuggestedPrompts on a surface without one must be a no-op, got: %v", err)
	}
}

// TestMuxIgnoresEmptyRoutes: an unset self-DM channel id must not become a route
// that swallows every channel.
func TestMuxIgnoresEmptyRoutes(t *testing.T) {
	app := &fakePlatform{}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"": &capablePlatform{}, "D1": nil})
	if _, err := mux.StartTurn(context.Background(), bot.Message{Thread: bot.Thread{Channel: "C9"}}); err != nil {
		t.Fatalf("an empty route must not capture other channels: %v", err)
	}
	if len(app.turns) != 1 {
		t.Errorf("app turns = %+v, want the C9 message", app.turns)
	}
}

// TestMuxForwardsStatusRenewalAndRecovery: both capabilities live on the
// surfaces, so a mux that does not forward them makes the core's renewal and
// restart recovery silently disappear in the real daemon.
func TestMuxForwardsStatusRenewalAndRecovery(t *testing.T) {
	ctx := context.Background()
	app := &capablePlatform{refreshInterval: 45 * time.Minute}
	dm := &capablePlatform{refreshInterval: 30 * time.Minute}
	mux := NewMultiPlatform(discardLogger(), app, map[string]bot.Platform{"D1": dm})

	if got := mux.StatusRefreshInterval(); got != 30*time.Minute {
		t.Fatalf("StatusRefreshInterval = %v, want the shortest surface interval", got)
	}
	if err := mux.RecoverInterruptedProgress(ctx, bot.Thread{Channel: "D1", ThreadTS: "1.1"}, "9.9"); err != nil {
		t.Fatalf("recover through the self-DM route: %v", err)
	}
	if len(dm.recoveries) != 1 || dm.recoveries[0] != "D1:9.9" {
		t.Fatalf("self-DM recoveries = %v, want the routed handle", dm.recoveries)
	}
	if err := mux.RecoverInterruptedProgress(ctx, bot.Thread{Channel: "C9", ThreadTS: "2.2"}, "9.8"); err != nil {
		t.Fatalf("recover through the default surface: %v", err)
	}
	if len(app.recoveries) != 1 || app.recoveries[0] != "C9:9.8" {
		t.Fatalf("app recoveries = %v, want the routed handle", app.recoveries)
	}

	plain := NewMultiPlatform(discardLogger(), &fakePlatform{}, nil)
	if got := plain.StatusRefreshInterval(); got != 0 {
		t.Fatalf("StatusRefreshInterval without a capable surface = %v, want 0", got)
	}
	if err := plain.RecoverInterruptedProgress(ctx, bot.Thread{Channel: "C9"}, "1.1"); err == nil {
		t.Fatal("recovery through a surface without the capability must fail, not clear the handle silently")
	}
}
