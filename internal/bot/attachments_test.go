package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tigersoldier/pi-chat/internal/config"
	"github.com/tigersoldier/pi-chat/internal/store"
	"github.com/tigersoldier/pi-gateway/protocol"
)

type trackingBody struct {
	*bytes.Reader
	closed bool
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

type ctxBoundBody struct {
	ctx    context.Context
	reader *bytes.Reader
	closed bool
}

func (b *ctxBoundBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.reader.Read(p)
}

func (b *ctxBoundBody) Close() error {
	b.closed = true
	return nil
}

type cancelingBody struct {
	cancel context.CancelFunc
	reader *bytes.Reader
	closed bool
}

func (b *cancelingBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.cancel()
	return n, err
}

func (b *cancelingBody) Close() error {
	b.closed = true
	return nil
}

func attachmentThreadWithConfig(t *testing.T, adjust func(*config.Config)) (*thread, *imagePlatform) {
	t.Helper()
	b, p, st := newTestBotWith(t, adjust)
	th := testThread(t, b, st)
	ip := &imagePlatform{fakePlatform: p}
	b.plat = ip
	return th, ip
}

func fileContent(data []byte, mime string) AttachmentContent {
	return AttachmentContent{MIMEType: mime, Size: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data))}
}

func TestPreparePromptSavesNonImageAttachmentAndNamesItsPath(t *testing.T) {
	th, p := imageThread(t)
	data := []byte("hello file\n")
	body := &trackingBody{Reader: bytes.NewReader(data)}
	p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return AttachmentContent{MIMEType: "text/plain", Size: int64(len(data)), Body: body}, nil
	}
	m := Message{
		Thread: Thread{Channel: "C1"},
		TS:     "1.3",
		Text:   "summarize this",
		Files:  []Attachment{{ID: "F123", Name: "notes.txt"}},
	}
	got, err := th.preparePrompt(context.Background(), m, observation{})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := th.attachmentDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "F123-notes.txt")
	want := fmt.Sprintf(`[file 1: "notes.txt" (text/plain, %s), saved at %s, from request]`, humanSize(int64(len(data))), path)
	if !strings.Contains(got.text, want) {
		t.Fatalf("prompt missing %q:\n%s", want, got.text)
	}
	if !strings.HasSuffix(got.text, "summarize this") || len(got.images) != 0 || len(got.warnings) != 0 {
		t.Fatalf("unexpected prompt: %+v", got)
	}
	saved, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("saved file = %q, %v", saved, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, %v; want 0700", dirInfo.Mode().Perm(), err)
	}
	if !body.closed {
		t.Fatal("attachment body was not closed")
	}
}

func TestPreparePromptDefaultsAFileOnlyRequest(t *testing.T) {
	th, p := imageThread(t)
	p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return fileContent([]byte("a"), "text/plain"), nil
	}
	got, err := th.preparePrompt(context.Background(), Message{
		Files: []Attachment{{ID: "F1", Name: "a.txt"}},
	}, observation{})
	if err != nil || len(got.images) != 0 || !strings.HasSuffix(got.text, "Please inspect the attached files.") {
		t.Fatalf("file-only prompt = %+v, %v", got, err)
	}
}

func TestPreparePromptKeepsConversationFilesInsideTheTranscriptBlock(t *testing.T) {
	th, p := imageThread(t)
	p.read = func(_ context.Context, _ string, f Attachment) (AttachmentContent, error) {
		return fileContent([]byte(f.ID), "text/plain"), nil
	}
	m := Message{
		Thread: Thread{Channel: "C1"},
		TS:     "1.3",
		Text:   "use both",
		Files:  []Attachment{{ID: "req", Name: "request.txt"}},
	}
	obs := th.compose([]Said{
		{TS: "1.1", UserID: "U2", Name: "Alice", Files: []Attachment{{ID: "ctx", Name: "context.txt"}}},
		{TS: "1.3", UserID: "U1", Files: m.Files},
	}, m.TS)
	got, err := th.preparePrompt(context.Background(), m, obs)
	if err != nil {
		t.Fatal(err)
	}
	contextNote := `[file 2: "context.txt" (text/plain, 3 B)`
	requestNote := `[file 1: "request.txt" (text/plain, 3 B)`
	ci, ri, close := strings.Index(got.text, contextNote), strings.Index(got.text, requestNote), strings.Index(got.text, transcriptClose)
	if ci == -1 || ri == -1 || close == -1 || ci > close || ri < close {
		t.Fatalf("context/request file notes are in the wrong place:\n%s", got.text)
	}
	if !strings.HasSuffix(got.text, "use both") {
		t.Fatalf("request must remain last:\n%s", got.text)
	}
}

func TestPreparePromptWarnsAndPreservesTextWhenAFileFails(t *testing.T) {
	th, p := imageThread(t)
	p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return AttachmentContent{}, errors.New("permission denied")
	}
	got, err := th.preparePrompt(context.Background(), Message{
		Text:  "fix the failing test",
		Files: []Attachment{{ID: "F1", Name: "data.csv"}},
	}, observation{})
	if err != nil || len(got.warnings) != 1 || !strings.Contains(got.text, "permission denied") || !strings.HasSuffix(got.text, "fix the failing test") {
		t.Fatalf("failed file discarded silently: %+v, %v", got, err)
	}
	if _, err := th.preparePrompt(context.Background(), Message{
		Files: []Attachment{{ID: "F1", Name: "data.csv"}},
	}, observation{}); err == nil {
		t.Fatal("an unreadable file-only request must not prompt the model")
	}
}

func TestPreparePromptEnforcesFileCountAndSizeLimits(t *testing.T) {
	t.Run("per-file limit", func(t *testing.T) {
		th, p := attachmentThreadWithConfig(t, func(cfg *config.Config) {
			cfg.Attachments.MaxFiles = 5
			cfg.Attachments.MaxFileMiB = 1
			cfg.Attachments.MaxTurnMiB = 2
			cfg.Attachments.MaxSessionMiB = 2
		})
		p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
			return AttachmentContent{MIMEType: "application/pdf", Size: 2 << 20, Body: io.NopCloser(bytes.NewReader(nil))}, nil
		}
		got, err := th.preparePrompt(context.Background(), Message{
			Text:  "read it",
			Files: []Attachment{{ID: "F1", Name: "big.pdf"}},
		}, observation{})
		if err != nil || len(got.warnings) != 1 || !strings.Contains(got.warnings[0], "1 MiB") || !strings.HasSuffix(got.text, "read it") {
			t.Fatalf("per-file limit: %+v, %v", got, err)
		}
	})
	t.Run("turn limit", func(t *testing.T) {
		th, p := attachmentThreadWithConfig(t, func(cfg *config.Config) {
			cfg.Attachments.MaxFiles = 5
			cfg.Attachments.MaxFileMiB = 1
			cfg.Attachments.MaxTurnMiB = 1
			cfg.Attachments.MaxSessionMiB = 2
		})
		data := bytes.Repeat([]byte{'x'}, 700<<10)
		p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
			return fileContent(data, "application/octet-stream"), nil
		}
		got, err := th.preparePrompt(context.Background(), Message{
			Text:  "read these",
			Files: []Attachment{{ID: "F1", Name: "a.bin"}, {ID: "F2", Name: "b.bin"}},
		}, observation{})
		if err != nil || len(got.warnings) != 1 || !strings.Contains(got.warnings[0], "1 MiB total file limit") || !strings.HasSuffix(got.text, "read these") {
			t.Fatalf("turn limit: %+v, %v", got, err)
		}
		dir, _ := th.attachmentDir()
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
			t.Fatalf("saved files = %v, %v; want one within the turn budget", entries, err)
		}
	})
	t.Run("file count", func(t *testing.T) {
		th, p := attachmentThreadWithConfig(t, func(cfg *config.Config) {
			cfg.Attachments.MaxFiles = 2
			cfg.Attachments.MaxFileMiB = 1
			cfg.Attachments.MaxTurnMiB = 3
			cfg.Attachments.MaxSessionMiB = 3
		})
		p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
			return fileContent([]byte("x"), "text/plain"), nil
		}
		got, err := th.preparePrompt(context.Background(), Message{
			Text: "read all",
			Files: []Attachment{
				{ID: "F1", Name: "a.txt"}, {ID: "F2", Name: "b.txt"}, {ID: "F3", Name: "c.txt"},
			},
		}, observation{})
		if err != nil || len(got.warnings) == 0 || !strings.Contains(got.text, "a.txt") || !strings.Contains(got.text, "b.txt") ||
			!strings.Contains(got.warnings[0], "at most 2 files") {
			t.Fatalf("file count: %+v, %v", got, err)
		}
		if strings.Contains(got.text, `[file 3:`) {
			t.Fatalf("third file should have been omitted:\n%s", got.text)
		}
	})
}

func TestPreparePromptPrunesOldSessionAttachmentsOverQuota(t *testing.T) {
	th, p := attachmentThreadWithConfig(t, func(cfg *config.Config) {
		cfg.Attachments.MaxFiles = 5
		cfg.Attachments.MaxFileMiB = 1
		cfg.Attachments.MaxTurnMiB = 2
		cfg.Attachments.MaxSessionMiB = 1
	})
	data := bytes.Repeat([]byte{'x'}, 600<<10)
	p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return fileContent(data, "application/octet-stream"), nil
	}
	prepare := func(id string) string {
		t.Helper()
		got, err := th.preparePrompt(context.Background(), Message{
			Text:  "inspect",
			Files: []Attachment{{ID: id, Name: "blob.bin"}},
		}, observation{})
		if err != nil || len(got.warnings) != 0 {
			t.Fatalf("prepare %s: %+v, %v", id, got, err)
		}
		dir, _ := th.attachmentDir()
		return filepath.Join(dir, id+"-blob.bin")
	}
	first := prepare("F1")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(first, old, old); err != nil {
		t.Fatal(err)
	}
	second := prepare("F2")
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old attachment survived the session quota: %v", err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Errorf("current attachment was pruned: %v", err)
	}
}

func TestDestroyRemovesTheSessionAttachmentStore(t *testing.T) {
	b, p, st := newTestBot(t)
	ip := &imagePlatform{fakePlatform: p}
	b.plat = ip
	ip.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return fileContent([]byte("data"), "text/plain"), nil
	}
	th := threadWithSession(t, b, st, "C1", "1700000000.000100")
	if _, err := th.preparePrompt(context.Background(), Message{
		Text:  "read",
		Files: []Attachment{{ID: "F1", Name: "a.txt"}},
	}, observation{}); err != nil {
		t.Fatal(err)
	}
	dir, err := th.attachmentDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("attachment store missing before delete: %v", err)
	}
	if _, err := th.destroy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("attachment store survived delete: %v", err)
	}
}

func TestSweepAttachmentsKeepsLiveAndRetiredStores(t *testing.T) {
	b, _, st := newTestBot(t)
	ctx := context.Background()
	mk := func(sessionPath string) string {
		t.Helper()
		key := attachmentKeyFor(sessionPath, "", "")
		dir := filepath.Join(b.stateDir(), threadDirName, key, "attachments")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	live := mk("/sessions/live.jsonl")
	retired := mk("/sessions/retired.jsonl")
	orphan := mk("/sessions/orphan.jsonl")
	orphanTranscript := filepath.Join(filepath.Dir(orphan), "observed-1.md")
	if err := os.WriteFile(orphanTranscript, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedThread(t, st, store.ThreadRow{
		ThreadKey: "T1:C1:1", WorkspaceID: "T1", ChannelID: "C1", ThreadTS: "1",
		SessionPath: "/sessions/live.jsonl", State: store.StateCold,
	})
	if err := st.RetireSession(ctx, store.RetiredSession{
		SessionPath: "/sessions/retired.jsonl", ThreadKey: "T1:C1:1", SessionName: "slack-t1-c1-1",
	}); err != nil {
		t.Fatal(err)
	}

	removed, err := b.SweepAttachments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != orphan {
		t.Fatalf("swept %v, want only %s", removed, orphan)
	}
	for _, dir := range []string{live, retired} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("kept store was swept: %s: %v", dir, err)
		}
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("orphan store survived: %v", err)
	}
	if _, err := os.Stat(orphanTranscript); err != nil {
		t.Errorf("sibling transcript was swept: %v", err)
	}
}

func TestPreparePromptKeepsAttachmentContextAliveUntilBodyClose(t *testing.T) {
	th, p := imageThread(t)
	data := bytes.Repeat([]byte{'x'}, 4096)
	var body *ctxBoundBody
	p.read = func(ctx context.Context, _ string, _ Attachment) (AttachmentContent, error) {
		body = &ctxBoundBody{ctx: ctx, reader: bytes.NewReader(data)}
		return AttachmentContent{MIMEType: "application/octet-stream", Size: int64(len(data)), Body: body}, nil
	}
	got, err := th.preparePrompt(context.Background(), Message{
		Text:  "read it",
		Files: []Attachment{{ID: "F1", Name: "blob.bin"}},
	}, observation{})
	if err != nil || len(got.warnings) != 0 || !strings.Contains(got.text, "blob.bin") {
		t.Fatalf("streamed attachment failed under its own read context: %+v, %v", got, err)
	}
	if body == nil || !body.closed {
		t.Fatal("attachment body was not closed")
	}
}

func TestPreparePromptLimitsImagesAndFilesIndependently(t *testing.T) {
	th, p := imageThread(t)
	p.read = func(_ context.Context, _ string, f Attachment) (AttachmentContent, error) {
		if strings.HasPrefix(f.ID, "img") {
			img := protocol.NewImage([]byte(f.ID), "image/png")
			return AttachmentContent{MIMEType: img.MIMEType, Image: &img}, nil
		}
		return fileContent([]byte("data"), "application/pdf"), nil
	}
	got, err := th.preparePrompt(context.Background(), Message{
		Text: "compare",
		Files: []Attachment{
			{ID: "img1", Name: "one.png"}, {ID: "img2", Name: "two.png"},
			{ID: "img3", Name: "three.png"}, {ID: "img4", Name: "four.png"},
			{ID: "doc1", Name: "report.pdf"},
		},
	}, observation{})
	if err != nil || len(got.images) != 4 || !strings.Contains(got.text, `"report.pdf"`) {
		t.Fatalf("a full image quota dropped the file: images=%d warnings=%v text=%s",
			len(got.images), got.warnings, got.text)
	}

	th2, p2 := attachmentThreadWithConfig(t, func(cfg *config.Config) {
		cfg.Attachments.MaxFiles = 2
		cfg.Attachments.MaxFileMiB = 1
		cfg.Attachments.MaxTurnMiB = 2
		cfg.Attachments.MaxSessionMiB = 3
	})
	p2.read = p.read
	got2, err := th2.preparePrompt(context.Background(), Message{
		Text: "compare",
		Files: []Attachment{
			{ID: "doc1", Name: "a.pdf"}, {ID: "doc2", Name: "b.pdf"},
			{ID: "doc3", Name: "c.pdf"}, {ID: "img1", Name: "pic.png"},
		},
	}, observation{})
	if err != nil || len(got2.images) != 1 || len(got2.warnings) != 1 ||
		!strings.Contains(got2.warnings[0], "at most 2 files") {
		t.Fatalf("a full file quota dropped the image: images=%d warnings=%v", len(got2.images), got2.warnings)
	}
}

func TestPreparePromptEnforcesStreamedLimitAndRemovesPartialFile(t *testing.T) {
	th, p := attachmentThreadWithConfig(t, func(cfg *config.Config) {
		cfg.Attachments.MaxFiles = 5
		cfg.Attachments.MaxFileMiB = 1
		cfg.Attachments.MaxTurnMiB = 2
		cfg.Attachments.MaxSessionMiB = 2
	})
	data := bytes.Repeat([]byte{'x'}, (1<<20)+1)
	body := &trackingBody{Reader: bytes.NewReader(data)}
	p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return AttachmentContent{MIMEType: "application/octet-stream", Body: body}, nil
	}
	got, err := th.preparePrompt(context.Background(), Message{
		Text:  "read it",
		Files: []Attachment{{ID: "F1", Name: "blob.bin"}},
	}, observation{})
	if err != nil || len(got.warnings) != 1 || !strings.Contains(got.warnings[0], "1 MiB") || !body.closed {
		t.Fatalf("unreported streamed size: %+v, closed=%v, err=%v", got, body.closed, err)
	}
	dir, _ := th.attachmentDir()
	if entries, err := os.ReadDir(dir); err == nil && len(entries) != 0 {
		t.Fatalf("partial attachment was left behind: %v", entries)
	}
}

func TestPreparePromptRemovesPartialFileOnCancellation(t *testing.T) {
	th, p := attachmentThreadWithConfig(t, func(cfg *config.Config) {
		cfg.Attachments.MaxFiles = 5
		cfg.Attachments.MaxFileMiB = 1
		cfg.Attachments.MaxTurnMiB = 2
		cfg.Attachments.MaxSessionMiB = 2
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := &cancelingBody{cancel: cancel, reader: bytes.NewReader(bytes.Repeat([]byte{'x'}, 64<<10))}
	p.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return AttachmentContent{MIMEType: "application/octet-stream", Body: body}, nil
	}
	got, err := th.preparePrompt(ctx, Message{
		Text:  "read it",
		Files: []Attachment{{ID: "F1", Name: "blob.bin"}},
	}, observation{})
	if err != nil || len(got.warnings) != 1 || !body.closed {
		t.Fatalf("canceled stream: %+v, closed=%v, err=%v", got, body.closed, err)
	}
	dir, _ := th.attachmentDir()
	if entries, err := os.ReadDir(dir); err == nil && len(entries) != 0 {
		t.Fatalf("canceled partial attachment was left behind: %v", entries)
	}
}

func TestAttachmentDirFollowsSessionPathAndResume(t *testing.T) {
	b, p, st := newTestBot(t)
	ip := &imagePlatform{fakePlatform: p}
	b.plat = ip
	ip.read = func(context.Context, string, Attachment) (AttachmentContent, error) {
		return fileContent([]byte("data"), "text/plain"), nil
	}
	th := threadWithSession(t, b, st, "C1", "1700000000.000100")
	if _, err := th.preparePrompt(context.Background(), Message{
		Text: "read", Files: []Attachment{{ID: "F1", Name: "a.txt"}},
	}, observation{}); err != nil {
		t.Fatal(err)
	}
	oldDir, err := th.attachmentDir()
	if err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(oldDir, "F1-a.txt")

	th.update(func(row *store.ThreadRow) { row.SessionPath = "/sessions/C1-2.jsonl" })
	newDir, err := th.attachmentDir()
	if err != nil || newDir == oldDir {
		t.Fatalf("new session path reused the old attachment store: %q vs %q, %v", newDir, oldDir, err)
	}

	th.update(func(row *store.ThreadRow) { row.SessionPath = "/sessions/C1.jsonl" })
	resumedDir, err := th.attachmentDir()
	if err != nil || resumedDir != oldDir {
		t.Fatalf("resumed session did not recover its attachment store: %q vs %q, %v", resumedDir, oldDir, err)
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("retired session attachment disappeared: %v", err)
	}
}

func TestAttachmentFileNameStaysInsideTheSessionDirectory(t *testing.T) {
	name := attachmentFileName(Attachment{ID: "../F1\n", Name: "../../evil\n.txt"})
	if strings.ContainsAny(name, "/\\\n\r") || strings.HasPrefix(name, ".") {
		t.Fatalf("unsafe attachment filename: %q", name)
	}
	dir := t.TempDir()
	if filepath.Dir(filepath.Join(dir, name)) != filepath.Clean(dir) {
		t.Fatalf("attachment escaped its directory: %q", name)
	}
}
