package bot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tigersoldier/pi-chat/internal/chattools"
	"github.com/tigersoldier/pi-chat/internal/config"
	"github.com/tigersoldier/pi-chat/internal/store"
)

type outboundPlatform struct {
	*fakePlatform
	uploads [][]OutboundFile
	threads []Thread
	err     error
	upload  func(context.Context, Thread, []OutboundFile) error
}

func (p *outboundPlatform) UploadOutboundFiles(ctx context.Context, t Thread, files []OutboundFile) error {
	p.uploads = append(p.uploads, append([]OutboundFile(nil), files...))
	p.threads = append(p.threads, t)
	if p.upload != nil {
		return p.upload(ctx, t, files)
	}
	return p.err
}

func outboundTestThread(t *testing.T, adjust func(*config.Config)) (*Bot, *outboundPlatform, *store.Store, *thread) {
	t.Helper()
	b, p, st := newTestBotWith(t, func(cfg *config.Config) {
		cfg.OutboundFiles.Enabled = true
		if adjust != nil {
			adjust(cfg)
		}
	})
	op := &outboundPlatform{fakePlatform: p}
	b.plat = op
	th := threadWithSession(t, b, st, "C1", "1700000000.000100")
	return b, op, st, th
}

func sendBinding(row store.ThreadRow) store.SessionToolBinding {
	return store.SessionToolBinding{
		SessionPath:      row.SessionPath,
		Provider:         "slack",
		Surface:          SurfaceApp,
		WorkspaceID:      row.WorkspaceID,
		ChannelID:        row.ChannelID,
		ThreadTS:         row.ThreadTS,
		Capabilities:     []string{"send_file"},
		ExtensionVersion: chattools.ExtensionVersion,
		State:            store.ToolBindingActive,
	}
}

func outboundErrorCode(t *testing.T, err error) string {
	t.Helper()
	var callErr *chattools.CallError
	if !errors.As(err, &callErr) {
		t.Fatalf("error %v is not a CallError", err)
	}
	return callErr.Code
}

func TestStageOutboundFileSnapshotsAndUploadsAtTurnEnd(t *testing.T) {
	b, op, _, th := outboundTestThread(t, nil)
	row := th.snapshot()
	source := filepath.Join(row.ProjectDir, "report.txt")
	if err := os.WriteFile(source, []byte("version one"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := newPromptTurnState()
	th.cur.Store(turn)
	result, err := b.StageOutboundFile(context.Background(), sendBinding(row),
		json.RawMessage(`{"path":"report.txt","caption":"Here is the report"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Text, `Staged "report.txt"`) || !strings.Contains(result.Text, "staging is not sending") {
		t.Fatalf("stage result = %q", result.Text)
	}
	staged := turn.stagedOutboundFiles()
	if len(staged) != 1 || staged[0].Name != "report.txt" || staged[0].Caption != "Here is the report" ||
		staged[0].Path == source || staged[0].SHA256 == "" {
		t.Fatalf("staged files = %+v", staged)
	}
	info, err := os.Stat(staged[0].Path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("staged file = %v, %v", info, err)
	}
	// The snapshot must not change when the agent edits the workspace file.
	if err := os.WriteFile(source, []byte("version two"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(staged[0].Path)
	if err != nil || string(data) != "version one" {
		t.Fatalf("snapshot changed: %q, %v", data, err)
	}
	if !th.finishOutboundFiles(context.Background(), turn, "Here is the report") {
		t.Fatal("finishOutboundFiles reported failure")
	}
	if len(op.uploads) != 1 || len(op.uploads[0]) != 1 || op.uploads[0][0].Name != "report.txt" ||
		op.threads[0].Channel != "C1" || op.threads[0].ThreadTS != row.ThreadTS {
		t.Fatalf("uploads = %+v, threads = %+v", op.uploads, op.threads)
	}
	if _, err := os.Stat(filepath.Dir(staged[0].Path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory survived upload: %v", err)
	}
}

func TestFinishOutboundFilesAddsDefaultCaptionForFileOnlyTurn(t *testing.T) {
	b, op, _, th := outboundTestThread(t, nil)
	row := th.snapshot()
	if err := os.WriteFile(filepath.Join(row.ProjectDir, "report.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := newPromptTurnState()
	th.cur.Store(turn)
	if _, err := b.StageOutboundFile(context.Background(), sendBinding(row),
		json.RawMessage(`{"path":"report.txt"}`)); err != nil {
		t.Fatal(err)
	}
	if !th.finishOutboundFiles(context.Background(), turn, "") {
		t.Fatal("finishOutboundFiles reported failure")
	}
	if len(op.uploads) != 1 || len(op.uploads[0]) != 1 || op.uploads[0][0].Caption != "Attached: report.txt" {
		t.Fatalf("uploads = %+v", op.uploads)
	}
}

func TestFinishOutboundFilesReportsUploadFailureAndCleansStaging(t *testing.T) {
	b, op, _, th := outboundTestThread(t, nil)
	row := th.snapshot()
	if err := os.WriteFile(filepath.Join(row.ProjectDir, "report.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := newPromptTurnState()
	th.cur.Store(turn)
	if _, err := b.StageOutboundFile(context.Background(), sendBinding(row),
		json.RawMessage(`{"path":"report.txt"}`)); err != nil {
		t.Fatal(err)
	}
	staged := turn.stagedOutboundFiles()
	op.err = errors.New("Slack needs files:write")
	if th.finishOutboundFiles(context.Background(), turn, "done") {
		t.Fatal("failed upload reported success")
	}
	notices := op.postedNotices()
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "could not be sent") ||
		!strings.Contains(notices[0].Text, "files:write") {
		t.Fatalf("failure notice = %+v", notices)
	}
	if _, err := os.Stat(filepath.Dir(staged[0].Path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory survived failure: %v", err)
	}
}

func TestStageOutboundFileRejectsUnsafeOrUnavailablePaths(t *testing.T) {
	t.Run("outside workspace", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, nil)
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row),
			json.RawMessage(`{"path":`+mustJSON(outside)+`}`))
		if code := outboundErrorCode(t, err); code != "path_outside_workspace" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("symlink escaping workspace", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, nil)
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(row.ProjectDir, "link.txt")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row),
			json.RawMessage(`{"path":"link.txt"}`))
		if code := outboundErrorCode(t, err); code != "path_outside_workspace" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("sensitive file", func(t *testing.T) {
		for _, rel := range []string{".env", ".envrc", "nested/.env.local", "id_rsa", "id_ecdsa", "nested/id_ed25519"} {
			t.Run(rel, func(t *testing.T) {
				b, _, _, th := outboundTestThread(t, nil)
				row := th.snapshot()
				th.cur.Store(newPromptTurnState())
				path := filepath.Join(row.ProjectDir, rel)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := b.StageOutboundFile(context.Background(), sendBinding(row),
					json.RawMessage(`{"path":`+mustJSON(rel)+`}`))
				if code := outboundErrorCode(t, err); code != "sensitive_file" {
					t.Fatalf("code = %q", code)
				}
			})
		}
	})
	t.Run("directory", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, nil)
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		if err := os.Mkdir(filepath.Join(row.ProjectDir, "folder"), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row),
			json.RawMessage(`{"path":"folder"}`))
		if code := outboundErrorCode(t, err); code != "not_a_file" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("no active turn", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, nil)
		row := th.snapshot()
		if err := os.WriteFile(filepath.Join(row.ProjectDir, "a.txt"), []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"a.txt"}`))
		if code := outboundErrorCode(t, err); code != "no_active_turn" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("self-DM surface", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, nil)
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		binding := sendBinding(row)
		binding.Surface = SurfaceSelfDM
		_, err := b.StageOutboundFile(context.Background(), binding, json.RawMessage(`{"path":"a.txt"}`))
		if code := outboundErrorCode(t, err); code != "unsupported_tool" {
			t.Fatalf("code = %q", code)
		}
	})
}

func mustJSON(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestStageOutboundFileEnforcesLimitsAndDeduplicates(t *testing.T) {
	t.Run("file count", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, func(cfg *config.Config) { cfg.OutboundFiles.MaxFiles = 1 })
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		for _, name := range []string{"a.txt", "b.txt"} {
			if err := os.WriteFile(filepath.Join(row.ProjectDir, name), []byte(name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"a.txt"}`)); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"b.txt"}`))
		if code := outboundErrorCode(t, err); code != "too_many_files" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("per file size", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, func(cfg *config.Config) { cfg.OutboundFiles.MaxFileMiB = 1 })
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		if err := os.WriteFile(filepath.Join(row.ProjectDir, "big.bin"), make([]byte, 1<<20+1), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"big.bin"}`))
		if code := outboundErrorCode(t, err); code != "file_too_large" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("turn total", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, func(cfg *config.Config) {
			cfg.OutboundFiles.MaxFiles = 5
			cfg.OutboundFiles.MaxFileMiB = 1
			cfg.OutboundFiles.MaxTurnMiB = 1
		})
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		for i, name := range []string{"a.bin", "b.bin"} {
			data := make([]byte, 700<<10)
			data[0] = byte('a' + i)
			if err := os.WriteFile(filepath.Join(row.ProjectDir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"a.bin"}`)); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"b.bin"}`))
		if code := outboundErrorCode(t, err); code != "turn_too_large" {
			t.Fatalf("code = %q", code)
		}
	})
	t.Run("duplicate content", func(t *testing.T) {
		b, _, _, th := outboundTestThread(t, nil)
		row := th.snapshot()
		th.cur.Store(newPromptTurnState())
		for _, name := range []string{"a.txt", "b.txt"} {
			if err := os.WriteFile(filepath.Join(row.ProjectDir, name), []byte("same"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"a.txt"}`)); err != nil {
			t.Fatal(err)
		}
		_, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"b.txt"}`))
		if code := outboundErrorCode(t, err); code != "already_staged" {
			t.Fatalf("code = %q", code)
		}
	})
}

func TestStageOutboundFileRejectsAfterTurnClosed(t *testing.T) {
	b, _, _, th := outboundTestThread(t, nil)
	row := th.snapshot()
	if err := os.WriteFile(filepath.Join(row.ProjectDir, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := newPromptTurnState()
	th.cur.Store(turn)
	turn.discardOutbound()
	_, err := b.StageOutboundFile(context.Background(), sendBinding(row), json.RawMessage(`{"path":"a.txt"}`))
	if code := outboundErrorCode(t, err); code != "turn_finished" {
		t.Fatalf("code = %q", code)
	}
}

func TestFinishOutboundFilesPostsWarningAfterUploadDeadline(t *testing.T) {
	oldTimeout, oldInterval := outboundUploadTimeout, outboundActivityInterval
	outboundUploadTimeout = 20 * time.Millisecond
	outboundActivityInterval = time.Millisecond
	t.Cleanup(func() { outboundUploadTimeout, outboundActivityInterval = oldTimeout, oldInterval })

	b, op, _, th := outboundTestThread(t, nil)
	row := th.snapshot()
	if err := os.WriteFile(filepath.Join(row.ProjectDir, "report.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := newPromptTurnState()
	th.cur.Store(turn)
	if _, err := b.StageOutboundFile(context.Background(), sendBinding(row),
		json.RawMessage(`{"path":"report.txt"}`)); err != nil {
		t.Fatal(err)
	}
	turn.mu.Lock()
	turn.lastActivity = time.Now().Add(-time.Hour)
	turn.mu.Unlock()
	op.upload = func(ctx context.Context, _ Thread, _ []OutboundFile) error {
		<-ctx.Done()
		return ctx.Err()
	}
	if th.finishOutboundFiles(context.Background(), turn, "done") {
		t.Fatal("expired upload reported success")
	}
	notices := op.postedNotices()
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "could not be sent") {
		t.Fatalf("expired upload warning = %+v", notices)
	}
	turn.mu.Lock()
	activity := turn.lastActivity
	turn.mu.Unlock()
	if time.Since(activity) > time.Minute {
		t.Fatalf("upload did not refresh turn activity: %v", activity)
	}
}

func TestNeededInstructionMentionsOutboundOnlyWithSendBinding(t *testing.T) {
	b, _, st := newTestBotWith(t, func(cfg *config.Config) { cfg.OutboundFiles.Enabled = true })
	th := testThread(t, b, st)
	th.update(func(row *store.ThreadRow) {
		row.SessionName = "adopted"
		row.SessionPath = "/sessions/adopted.jsonl"
	})
	if got := th.neededInstruction(context.Background()); strings.Contains(got, "chat_send_file") {
		t.Fatalf("instruction without send binding mentions outbound tool:\n%s", got)
	}
	if err := st.BindSessionToolBinding(context.Background(), store.SessionToolBinding{
		SessionPath: "/sessions/adopted.jsonl", Provider: "slack", Surface: SurfaceApp,
		WorkspaceID: "T1", ChannelID: "C1", ThreadTS: "1700000000.000100",
		Capabilities: []string{"send_file"}, ExtensionVersion: chattools.ExtensionVersion,
		State: store.ToolBindingActive,
	}, false); err != nil {
		t.Fatal(err)
	}
	if got := th.neededInstruction(context.Background()); !strings.Contains(got, "chat_send_file") {
		t.Fatalf("instruction with send binding omitted outbound tool:\n%s", got)
	}
}

func TestSweepOutboundRemovesOrphanedStaging(t *testing.T) {
	b, _, _ := newTestBot(t)
	root := filepath.Join(b.stateDir(), outboundStageDirName)
	orphan := filepath.Join(root, "turn-old")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "upload-x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := b.SweepOutbound(context.Background())
	if err != nil || len(removed) != 1 || removed[0] != orphan {
		t.Fatalf("SweepOutbound = %v, %v", removed, err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan survived: %v", err)
	}
}

func TestPiArgsAddsExtensionForOutboundOnlyAppSurface(t *testing.T) {
	b, _, _ := newTestBotWith(t, func(cfg *config.Config) {
		cfg.ChatTools.Enabled = false
		cfg.OutboundFiles.Enabled = true
	})
	project := workspaceProject(t, b, "make a report")
	appArgs := b.piArgs(project, SurfaceApp)
	if countFlag(appArgs, "--extension") != 1 || !strings.Contains(flagValue(t, appArgs, "--append-system-prompt"), "chat_send_file") {
		t.Fatalf("app piArgs = %v, want extension and outbound instruction", appArgs)
	}
	selfArgs := b.piArgs(project, SurfaceSelfDM)
	if countFlag(selfArgs, "--extension") != 0 || strings.Contains(flagValue(t, selfArgs, "--append-system-prompt"), "chat_send_file") {
		t.Fatalf("self-DM piArgs = %v, want no outbound extension or instruction", selfArgs)
	}
}

func TestSessionToolCapabilitiesKeepReadAndSendIndependent(t *testing.T) {
	b, _, _ := newTestBotWith(t, func(cfg *config.Config) {
		cfg.ChatTools.Enabled = false
		cfg.OutboundFiles.Enabled = true
	})
	if got := b.sessionToolCapabilities(SurfaceApp); len(got) != 1 || got[0] != "send_file" {
		t.Fatalf("app capabilities = %v, want only send_file", got)
	}
	if got := b.sessionToolCapabilities(SurfaceSelfDM); len(got) != 0 {
		t.Fatalf("self-DM capabilities = %v, want none", got)
	}
	b.cfg.ChatTools.Enabled = true
	if got := b.sessionToolCapabilities(SurfaceApp); len(got) != 4 {
		t.Fatalf("read + send capabilities = %v", got)
	}
}
