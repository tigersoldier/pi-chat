package bot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tigersoldier/pi-chat/internal/chattools"
	"github.com/tigersoldier/pi-chat/internal/store"
)

const (
	outboundStageDirName = "outbound"
	maxOutboundCaption   = 1000
	maxOutboundPathBytes = 4096
)

var (
	outboundUploadTimeout    = 2 * time.Minute
	outboundActivityInterval = 30 * time.Second
	errOutboundTooLarge      = errors.New("outbound file exceeds its size limit")
	errOutboundClosed        = errors.New("the turn is no longer accepting files")
)

func outboundErr(code, message string) error {
	return &chattools.CallError{Code: code, Message: message}
}

// StageOutboundFile implements chattools.OutboundStager. It resolves the active
// turn from the durable session binding, validates that the requested path is a
// regular file inside that session's workspace (or its inbound attachment
// store), and snapshots its bytes into the turn's private staging directory.
func (b *Bot) StageOutboundFile(ctx context.Context, binding store.SessionToolBinding, raw json.RawMessage) (chattools.ToolResult, error) {
	if !b.cfg.OutboundFiles.Enabled {
		return chattools.ToolResult{}, outboundErr("unsupported_tool", "Outbound file sending is not enabled.")
	}
	if binding.Surface != SurfaceApp {
		return chattools.ToolResult{}, outboundErr("unsupported_tool", "This chat surface cannot upload files.")
	}
	var params struct {
		Path    string `json:"path"`
		Caption string `json:"caption"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&params); err != nil {
		return chattools.ToolResult{}, outboundErr("invalid_request", "chat_send_file needs a path and optional caption.")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return chattools.ToolResult{}, outboundErr("invalid_request", "Malformed chat_send_file arguments.")
	}
	requestedPath := strings.TrimSpace(params.Path)
	if requestedPath == "" || len(requestedPath) > maxOutboundPathBytes || strings.ContainsRune(requestedPath, 0) {
		return chattools.ToolResult{}, outboundErr("invalid_path", "chat_send_file needs a valid file path inside this session's workspace.")
	}
	caption := strings.TrimSpace(params.Caption)
	if utf8.RuneCountInString(caption) > maxOutboundCaption {
		return chattools.ToolResult{}, outboundErr("invalid_request", "The file caption is too long.")
	}

	thread := Thread{
		Workspace: binding.WorkspaceID,
		Channel:   binding.ChannelID,
		ThreadTS:  binding.ThreadTS,
		Surface:   binding.Surface,
	}
	th, ok := b.tracked(thread)
	if !ok {
		return chattools.ToolResult{}, outboundErr("no_active_turn", "There is no active pi-chat turn for this session.")
	}
	row := th.snapshot()
	if row.SessionPath == "" || row.SessionPath != binding.SessionPath {
		return chattools.ToolResult{}, outboundErr("no_active_turn", "This session is not the thread's active session.")
	}
	st := th.cur.Load()
	if st == nil {
		return chattools.ToolResult{}, outboundErr("no_active_turn", "Files can only be staged while a pi-chat turn is running.")
	}

	resolved, rel, err := resolveOutboundPath(th, row, requestedPath)
	if err != nil {
		return chattools.ToolResult{}, err
	}
	if outboundPathDenied(rel) {
		return chattools.ToolResult{}, outboundErr("sensitive_file", "That file is not allowed to be sent from the workspace.")
	}
	src, err := os.Open(resolved)
	if err != nil {
		return chattools.ToolResult{}, outboundErr("file_unavailable", "The file could not be opened.")
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return chattools.ToolResult{}, outboundErr("file_unavailable", "The file could not be inspected.")
	}
	if !info.Mode().IsRegular() {
		return chattools.ToolResult{}, outboundErr("not_a_file", "Only regular files can be sent.")
	}

	limits := b.cfg.OutboundFiles
	maxFiles := limits.MaxFiles
	if maxFiles <= 0 {
		maxFiles = 5
	}
	maxFileMiB := limits.MaxFileMiB
	if maxFileMiB <= 0 {
		maxFileMiB = 25
	}
	maxTurnMiB := limits.MaxTurnMiB
	if maxTurnMiB <= 0 {
		maxTurnMiB = 100
	}
	maxFileBytes := int64(maxFileMiB) << 20
	maxTurnBytes := int64(maxTurnMiB) << 20
	if info.Size() > maxFileBytes {
		return chattools.ToolResult{}, outboundErr("file_too_large", fmt.Sprintf("The file exceeds the %d MiB limit.", maxFileMiB))
	}
	if ctx.Err() != nil {
		return chattools.ToolResult{}, ctx.Err()
	}

	dir, err := st.ensureOutboundDir(b.stateDir())
	if err != nil {
		if errors.Is(err, errOutboundClosed) {
			return chattools.ToolResult{}, outboundErr("turn_finished", "This turn is no longer accepting files.")
		}
		return chattools.ToolResult{}, outboundErr("staging_unavailable", "The turn's upload staging directory is unavailable.")
	}
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return chattools.ToolResult{}, outboundErr("staging_unavailable", "The turn's upload staging directory is unavailable.")
	}
	tmpName := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	written, hash, mime, err := copyOutbound(ctx, tmp, src, maxFileBytes)
	if err != nil {
		cleanupTmp()
		if errors.Is(err, errOutboundTooLarge) {
			return chattools.ToolResult{}, outboundErr("file_too_large", fmt.Sprintf("The file exceeds the %d MiB limit.", maxFileMiB))
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return chattools.ToolResult{}, err
		}
		return chattools.ToolResult{}, outboundErr("file_unavailable", "The file could not be read.")
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return chattools.ToolResult{}, outboundErr("staging_unavailable", "The file could not be staged.")
	}
	outbound := OutboundFile{
		Path:     tmpName,
		Name:     safeOutboundName(filepath.Base(resolved)),
		MIMEType: mime,
		Size:     written,
		SHA256:   hash,
		Caption:  caption,
	}

	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmpName)
		return chattools.ToolResult{}, err
	}
	if err := st.commitOutbound(resolved, outbound, maxFiles, maxTurnBytes); err != nil {
		_ = os.Remove(tmpName)
		if errors.Is(err, errOutboundClosed) {
			return chattools.ToolResult{}, outboundErr("turn_finished", "This turn is no longer accepting files.")
		}
		return chattools.ToolResult{}, err
	}
	return chattools.ToolResult{Text: fmt.Sprintf(
		"Staged %q (%s, %s) for this reply. It will be uploaded to Slack when the turn finishes; staging is not sending.",
		outbound.Name, outbound.MIMEType, humanSize(outbound.Size))}, nil
}

func resolveOutboundPath(th *thread, row store.ThreadRow, requested string) (string, string, error) {
	base := row.Cwd
	if base == "" {
		base = row.ProjectDir
	}
	candidate := requested
	if !filepath.IsAbs(candidate) {
		if base == "" {
			return "", "", outboundErr("path_outside_workspace", "This session has no workspace directory for that file.")
		}
		candidate = filepath.Join(base, candidate)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(candidate))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", outboundErr("file_not_found", "The file does not exist in this session's workspace.")
		}
		return "", "", outboundErr("invalid_path", "The file path could not be resolved.")
	}
	roots := []string{row.Cwd, row.ProjectDir}
	if dir, err := th.attachmentDir(); err == nil {
		roots = append(roots, dir)
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if rel == "." {
			continue
		}
		return resolved, rel, nil
	}
	return "", "", outboundErr("path_outside_workspace", "Files can only be sent from this session's workspace or its attachment store.")
}

func outboundPathDenied(rel string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		lower := strings.ToLower(part)
		switch lower {
		case ".git", ".ssh", ".gnupg", ".netrc":
			return true
		}
		if strings.HasPrefix(lower, ".env") ||
			strings.HasPrefix(lower, "id_rsa") || strings.HasPrefix(lower, "id_ed25519") ||
			strings.HasPrefix(lower, "id_ecdsa") || strings.HasPrefix(lower, "id_dsa") {
			return true
		}
	}
	return false
}

func safeOutboundName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return "file"
	}
	if utf8.RuneCountInString(out) > 160 {
		runes := []rune(out)
		ext := []rune(filepath.Ext(out))
		if len(ext) > 16 {
			ext = nil
		}
		out = string(runes[:160-len(ext)]) + string(ext)
	}
	return out
}

func copyOutbound(ctx context.Context, dst io.Writer, src io.Reader, maxBytes int64) (int64, string, string, error) {
	h := sha256.New()
	buf := make([]byte, 32*1024)
	prefix := make([]byte, 0, 512)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", "", err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				return 0, "", "", errOutboundTooLarge
			}
			chunk := buf[:n]
			if len(prefix) < cap(prefix) {
				take := min(cap(prefix)-len(prefix), len(chunk))
				prefix = append(prefix, chunk[:take]...)
			}
			h.Write(chunk)
			if _, err := dst.Write(chunk); err != nil {
				return 0, "", "", err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, "", "", readErr
		}
	}
	return written, hex.EncodeToString(h.Sum(nil)), safeMIME(http.DetectContentType(prefix)), nil
}

func (s *turnState) ensureOutboundDir(stateDir string) (string, error) {
	s.outboundMu.Lock()
	defer s.outboundMu.Unlock()
	if s.outboundClosed {
		return "", errOutboundClosed
	}
	if s.outboundDir != "" {
		return s.outboundDir, nil
	}
	root := filepath.Join(stateDir, outboundStageDirName)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(root, "turn-")
	if err != nil {
		return "", err
	}
	s.outboundDir = dir
	return dir, nil
}

func (s *turnState) commitOutbound(source string, file OutboundFile, maxFiles int, maxTurnBytes int64) error {
	s.outboundMu.Lock()
	defer s.outboundMu.Unlock()
	if s.outboundClosed {
		return errOutboundClosed
	}
	existing := -1
	for i, src := range s.outboundSources {
		if src == source {
			existing = i
			break
		}
	}
	for i := range s.outboundFiles {
		if i != existing && s.outboundFiles[i].SHA256 == file.SHA256 {
			return outboundErr("already_staged", fmt.Sprintf("This file content is already staged as %q.", s.outboundFiles[i].Name))
		}
	}
	if existing < 0 && len(s.outboundFiles) >= maxFiles {
		return outboundErr("too_many_files", fmt.Sprintf("A turn can send at most %d files.", maxFiles))
	}
	var total int64
	for i := range s.outboundFiles {
		if i != existing {
			total += s.outboundFiles[i].Size
		}
	}
	if total+file.Size > maxTurnBytes {
		return outboundErr("turn_too_large", "The files for this turn exceed the outbound size limit.")
	}
	if existing >= 0 {
		oldPath := s.outboundFiles[existing].Path
		s.outboundFiles[existing] = file
		s.outboundSources[existing] = source
		_ = os.Remove(oldPath)
		return nil
	}
	s.outboundFiles = append(s.outboundFiles, file)
	s.outboundSources = append(s.outboundSources, source)
	return nil
}

func (s *turnState) stagedOutboundFiles() []OutboundFile {
	s.outboundMu.Lock()
	defer s.outboundMu.Unlock()
	return append([]OutboundFile(nil), s.outboundFiles...)
}

func (s *turnState) takeOutboundFiles() []OutboundFile {
	s.outboundMu.Lock()
	defer s.outboundMu.Unlock()
	s.outboundClosed = true
	return append([]OutboundFile(nil), s.outboundFiles...)
}

func (s *turnState) discardOutbound() {
	s.outboundMu.Lock()
	s.outboundClosed = true
	dir := s.outboundDir
	s.outboundDir = ""
	s.outboundFiles = nil
	s.outboundSources = nil
	s.outboundMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// finishOutboundFiles uploads the staged files after the reply text has been
// delivered, then removes the staging directory. It returns false when an
// upload failed after reporting a visible warning.
func (th *thread) finishOutboundFiles(ctx context.Context, st *turnState, final string) bool {
	files := st.takeOutboundFiles()
	if len(files) == 0 {
		st.discardOutbound()
		return true
	}
	defer st.discardOutbound()
	noticeCtx, noticeCancel := context.WithTimeout(context.WithoutCancel(ctx), renderTerminalTimeout)
	defer noticeCancel()
	if strings.TrimSpace(final) == "" && strings.TrimSpace(files[0].Caption) == "" {
		names := make([]string, 0, len(files))
		for _, file := range files {
			names = append(names, file.Name)
		}
		files[0].Caption = "Attached: " + strings.Join(names, ", ")
	}
	uploader, ok := th.b.plat.(OutboundUploader)
	if !ok {
		th.log.Warn("the chat surface cannot upload outbound files", "thread", th.key, "files", len(files))
		th.b.reply(noticeCtx, Notice{Thread: &th.t, Channel: th.t.Channel,
			Text: "Files could not be sent: this chat surface cannot upload files."})
		return false
	}
	uploadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboundUploadTimeout)
	defer cancel()
	st.noteActivity()
	stopActivity := make(chan struct{})
	activityDone := make(chan struct{})
	go func() {
		defer close(activityDone)
		ticker := time.NewTicker(outboundActivityInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				st.noteActivity()
			case <-stopActivity:
				return
			}
		}
	}()
	err := uploader.UploadOutboundFiles(uploadCtx, th.t, files)
	close(stopActivity)
	<-activityDone
	if err != nil {
		th.log.Warn("cannot upload outbound files to chat", "thread", th.key, "files", len(files), "error", err)
		th.b.reply(noticeCtx, Notice{Thread: &th.t, Channel: th.t.Channel,
			Text: "Some files could not be sent to Slack: " + PublicMessage(err)})
		return false
	}
	th.log.Info("uploaded outbound files to chat", "thread", th.key, "files", len(files))
	return true
}

// SweepOutbound removes staging directories left by a previous process. No turn
// is running when startup calls it, so every entry under the staging root is an
// orphan.
func (b *Bot) SweepOutbound(_ context.Context) ([]string, error) {
	root := filepath.Join(b.stateDir(), outboundStageDirName)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		if err := os.RemoveAll(path); err != nil {
			b.log.Warn("cannot sweep orphaned outbound staging", "path", path, "error", err)
			continue
		}
		removed = append(removed, path)
	}
	return removed, nil
}
