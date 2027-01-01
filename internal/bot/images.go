package bot

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tigersoldier/pi-gateway/protocol"
)

const (
	maxPromptImages = 4
	maxImageReads   = 8
	// 10 MiB of image bytes after base64 encoding, with ample room for text,
	// JSON and command framing under the gateway's 16 MiB frame limit.
	imageDataBudget = (10 << 20) / 3 * 4

	attachmentReadTimeout = 30 * time.Second
	attachmentsTimeout    = 90 * time.Second
)

var errAttachmentTooLarge = errors.New("attachment exceeds its size limit")

type observedFile struct {
	file   Attachment
	source string
}

type preparedPrompt struct {
	text     string
	images   []protocol.ImageContent
	warnings []string
}

// cancelOnClose keeps an attachment read context alive for the whole streamed
// body. The Slack request context owns the response body, so canceling it as
// soon as OpenAttachment returns would abort later body reads.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// attachmentName is bounded and quoted, so a filename cannot introduce a fake
// author or a new line in the transcript. The raw name is never used as a path.
func attachmentName(f Attachment) string {
	name := f.Name
	if name == "" {
		name = f.ID
	}
	if len(name) > 160 {
		name = name[:160] + "…"
	}
	return strconv.Quote(name)
}

func attachmentSummary(files []Attachment) string {
	if len(files) == 0 {
		return ""
	}
	names := make([]string, 0, min(len(files), maxImageReads))
	for _, f := range files[:min(len(files), maxImageReads)] {
		names = append(names, attachmentName(f))
	}
	if len(files) > maxImageReads {
		names = append(names, fmt.Sprintf("%d more", len(files)-maxImageReads))
	}
	return " [attachments: " + strings.Join(names, ", ") + "]"
}

// preparePrompt fetches the attachments this turn will carry. The adapter owns
// authenticated downloads; the core owns limits, dedupe, the distinction
// between somebody's conversation and the actual request, and the session-local
// file store for non-image uploads.
func (th *thread) preparePrompt(ctx context.Context, m Message, obs observation) (preparedPrompt, error) {
	ctx, cancel := context.WithTimeout(ctx, attachmentsTimeout)
	defer cancel()
	out := preparedPrompt{}
	reader, supports := th.b.plat.(AttachmentReader)
	canRead := supports && reader.CanReadAttachment(m.Thread.Channel)

	files := make([]observedFile, 0, len(m.Files)+len(obs.files))
	for _, f := range m.Files {
		files = append(files, observedFile{file: f, source: "request"})
	}
	files = append(files, obs.files...)

	limits := th.b.cfg.Attachments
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
	maxSessionMiB := limits.MaxSessionMiB
	if maxSessionMiB <= 0 {
		maxSessionMiB = 200
	}
	maxFileBytes := int64(maxFileMiB) << 20
	maxTurnBytes := int64(maxTurnMiB) << 20
	maxSessionBytes := int64(maxSessionMiB) << 20

	seen := make(map[string]bool)
	requestNotes, contextNotes := []string{}, []string{}
	imageBudget, fileBudget, reads := imageDataBudget, maxTurnBytes, 0
	triggerImages, triggerFiles, fileCount := 0, 0, 0
	var savedPaths []string
	var attachmentDir string

	for _, f := range files {
		if f.file.ID != "" && seen[f.file.ID] {
			continue
		}
		seen[f.file.ID] = true
		if reads >= maxImageReads {
			out.warnings = append(out.warnings, fmt.Sprintf(
				"Additional attachments omitted: a turn reads at most %d attachments, carries at most %d images and saves at most %d files.",
				maxImageReads, maxPromptImages, maxFiles))
			break
		}
		reads++

		var content AttachmentContent
		var err error
		if !canRead {
			err = errors.New("this platform cannot read attachments")
		} else {
			readCtx, readCancel := context.WithTimeout(ctx, attachmentReadTimeout)
			content, err = reader.OpenAttachment(readCtx, m.Thread.Channel, f.file)
			if err == nil && content.Body != nil {
				content.Body = &cancelOnClose{ReadCloser: content.Body, cancel: readCancel}
			} else {
				readCancel()
			}
		}
		if err == nil && content.Image != nil && content.Body != nil {
			_ = content.Body.Close()
			content.Body = nil
		}
		if err == nil && content.Image != nil && len(out.images) >= maxPromptImages {
			err = fmt.Errorf("at most %d images are carried per turn", maxPromptImages)
		}
		if err == nil && content.Image == nil && content.Body != nil && fileCount >= maxFiles {
			_ = content.Body.Close()
			content.Body = nil
			err = fmt.Errorf("at most %d files are saved per turn", maxFiles)
		}

		note := ""
		switch {
		case err != nil:
			// Reported below, with the attachment's name.
		case content.Image != nil:
			img := *content.Image
			switch {
			case img.Data == "" || img.Type != "image":
				err = errors.New("attachment returned no image content")
			case len(img.Data) > imageBudget:
				err = errors.New("image exceeds the turn's 10 MiB total image limit")
			default:
				imageBudget -= len(img.Data)
				out.images = append(out.images, img)
				note = fmt.Sprintf("[image %d: %s, from %s]", len(out.images), attachmentName(f.file), f.source)
				if f.source == "request" {
					triggerImages++
				}
			}
		case content.Body != nil:
			switch {
			case content.Size > maxFileBytes:
				_ = content.Body.Close()
				content.Body = nil
				err = fmt.Errorf("file exceeds the %d MiB limit", maxFileMiB)
			case content.Size > fileBudget:
				_ = content.Body.Close()
				content.Body = nil
				err = fmt.Errorf("file exceeds the turn's %d MiB total file limit", maxTurnMiB)
			default:
				if attachmentDir == "" {
					attachmentDir, err = th.attachmentDir()
				}
				if err != nil {
					_ = content.Body.Close()
					content.Body = nil
					err = errors.New("cannot locate the session attachment store")
				}
				if err == nil {
					maxAllowed := min(maxFileBytes, fileBudget)
					var path string
					var size int64
					var mime string
					var saveErr error
					owned := content
					content.Body = nil
					path, size, mime, saveErr = th.saveAttachment(ctx, attachmentDir, f.file, owned, maxAllowed)
					if saveErr != nil {
						if errors.Is(saveErr, errAttachmentTooLarge) {
							if maxAllowed == maxFileBytes {
								saveErr = fmt.Errorf("file exceeds the %d MiB limit", maxFileMiB)
							} else {
								saveErr = fmt.Errorf("file exceeds the turn's %d MiB total file limit", maxTurnMiB)
							}
						}
						err = saveErr
					} else {
						fileBudget -= size
						fileCount++
						savedPaths = append(savedPaths, path)
						note = fmt.Sprintf("[file %d: %s (%s, %s), saved at %s, from %s]",
							fileCount, attachmentName(f.file), safeMIME(mime), humanSize(size), path, f.source)
						if f.source == "request" {
							triggerFiles++
						}
					}
				}
			}
		default:
			err = errors.New("attachment returned no readable content")
		}

		if err != nil {
			if content.Body != nil {
				_ = content.Body.Close()
			}
			note = fmt.Sprintf("[attachment %s unavailable: %s]", attachmentName(f.file), err)
			out.warnings = append(out.warnings, note)
		}
		if f.source == "request" {
			requestNotes = append(requestNotes, note)
		} else {
			contextNotes = append(contextNotes, note)
		}
	}
	if attachmentDir != "" && len(savedPaths) > 0 {
		th.pruneAttachments(attachmentDir, savedPaths, maxSessionBytes)
	}

	trigger := trimPrompt(m.Text)
	if strings.TrimSpace(trigger) == "" {
		if triggerImages+triggerFiles == 0 {
			return out, fmt.Errorf("I could not read the attached files: %s", strings.Join(out.warnings, "\n"))
		}
		trigger = "Please inspect the attached files."
		if triggerFiles == 0 {
			trigger = "Please inspect the attached images."
		}
	}
	if len(contextNotes) > 0 {
		// Keep metadata about overheard attachments inside the conversation block.
		obs.block = strings.TrimSuffix(obs.block, transcriptClose) + strings.Join(contextNotes, "\n") + "\n" + transcriptClose
	}
	if len(requestNotes) > 0 {
		trigger = strings.Join(requestNotes, "\n") + "\n\n" + trigger
	}
	out.text = obs.prompt(trigger)
	return out, nil
}

// saveAttachment writes one non-image upload into the session's private
// attachment directory and returns its absolute path, size and MIME type.
func (th *thread) saveAttachment(ctx context.Context, dir string, f Attachment, content AttachmentContent, maxBytes int64) (string, int64, string, error) {
	if content.Body == nil {
		return "", 0, "", errors.New("attachment returned no readable content")
	}
	defer content.Body.Close()
	if maxBytes <= 0 {
		return "", 0, "", errAttachmentTooLarge
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, "", errors.New("cannot create the session attachment directory")
	}
	path := filepath.Join(dir, attachmentFileName(f))
	if filepath.Dir(path) != filepath.Clean(dir) {
		return "", 0, "", errors.New("cannot choose a safe attachment filename")
	}
	tmp, err := os.CreateTemp(dir, ".incoming-*")
	if err != nil {
		return "", 0, "", errors.New("cannot create the attachment file")
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	written, copyErr := copyAttachment(ctx, tmp, content.Body, maxBytes)
	if copyErr != nil {
		cleanup()
		return "", 0, "", copyErr
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", 0, "", errors.New("cannot finish writing the attachment file")
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", 0, "", errors.New("cannot save the attachment file")
	}
	return path, written, safeMIME(content.MIMEType), nil
}

func copyAttachment(ctx context.Context, dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				return written, errAttachmentTooLarge
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return written, errors.New("cannot write the attachment file")
			}
		}
		if readErr == io.EOF {
			return written, nil
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return written, ctx.Err()
			}
			return written, errors.New("cannot read the Slack file download")
		}
	}
}

// attachmentDir is the session's private directory for non-image uploads. It
// is keyed by the session path, so /new gets a fresh directory and /resume
// finds the retired session's files again.
func (th *thread) attachmentDir() (string, error) {
	key := th.attachmentKey()
	if key == "" {
		return "", errors.New("no session identity for attachments")
	}
	return filepath.Join(th.b.stateDir(), threadDirName, key, "attachments"), nil
}

func (th *thread) attachmentKey() string {
	row := th.snapshot()
	return attachmentKeyFor(row.SessionPath, row.SessionID, th.t.SessionName())
}

func attachmentKeyFor(sessionPath, sessionID, fallback string) string {
	id := sessionPath
	if id == "" {
		id = sessionID
	}
	if id == "" {
		if fallback == "" {
			return ""
		}
		id = "thread:" + fallback
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:12])
}

func (th *thread) removeAttachmentStore(sessionPath, sessionID string) {
	key := attachmentKeyFor(sessionPath, sessionID, "")
	if key == "" {
		return
	}
	dir := filepath.Join(th.b.stateDir(), threadDirName, key, "attachments")
	if err := os.RemoveAll(dir); err != nil {
		th.log.Warn("cannot remove the session attachment store", "path", dir, "error", err)
	}
}

// pruneAttachments keeps the session attachment store under its byte budget by
// removing the oldest files. Files from the current turn are never pruned.
func (th *thread) pruneAttachments(dir string, keep []string, limit int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keepSet := make(map[string]bool, len(keep))
	for _, path := range keep {
		keepSet[filepath.Clean(path)] = true
	}
	type item struct {
		path string
		size int64
		mod  time.Time
	}
	items := make([]item, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		items = append(items, item{path: path, size: info.Size(), mod: info.ModTime()})
		total += info.Size()
	}
	if total <= limit {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mod.Equal(items[j].mod) {
			return items[i].path < items[j].path
		}
		return items[i].mod.Before(items[j].mod)
	})
	for _, it := range items {
		if total <= limit {
			break
		}
		if keepSet[filepath.Clean(it.path)] {
			continue
		}
		if err := os.Remove(it.path); err == nil {
			total -= it.size
			th.log.Debug("pruned an old session attachment", "path", it.path)
		}
	}
}

// SweepAttachments removes attachment stores whose session no longer appears in
// the thread table or the retired-session table. Live and resumable sessions
// keep their files.
func (b *Bot) SweepAttachments(ctx context.Context) ([]string, error) {
	rows, err := b.store.Threads(ctx)
	if err != nil {
		return nil, err
	}
	retired, err := b.store.RetiredSessions(ctx, "")
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool)
	for _, row := range rows {
		if key := attachmentKeyFor(row.SessionPath, row.SessionID, ""); key != "" {
			keep[key] = true
		}
	}
	for _, row := range retired {
		if key := attachmentKeyFor(row.SessionPath, "", ""); key != "" {
			keep[key] = true
		}
	}
	root := filepath.Join(b.stateDir(), threadDirName)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, entry := range entries {
		if !entry.IsDir() || keep[entry.Name()] {
			continue
		}
		dir := filepath.Join(root, entry.Name(), "attachments")
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			b.log.Warn("cannot sweep an orphaned attachment store", "path", dir, "error", err)
			continue
		}
		removed = append(removed, dir)
	}
	return removed, nil
}

func attachmentFileName(f Attachment) string {
	id := safeAttachmentSegment(f.ID)
	if id == "" {
		id = "file"
	}
	name := strings.ReplaceAll(f.Name, "\\", "/")
	name = filepath.Base(name)
	safe := safeAttachmentSegment(name)
	if safe == "" {
		safe = "file"
	}
	return id + "-" + safe
}

func safeAttachmentSegment(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if out == "" {
		return ""
	}
	const maxLen = 100
	if len(out) > maxLen {
		ext := filepath.Ext(out)
		if len(ext) > 16 {
			ext = ""
		}
		out = out[:maxLen-len(ext)] + ext
	}
	return out
}

func safeMIME(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if i := strings.IndexByte(raw, ';'); i >= 0 {
		raw = raw[:i]
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '/', r == '+', r == '-', r == '.', r == '_':
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), "/")
	if out == "" || len(out) > 100 {
		return "application/octet-stream"
	}
	return out
}

func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	const unit = 1024
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
