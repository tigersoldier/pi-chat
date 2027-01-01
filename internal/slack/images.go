package slack

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/tigersoldier/pi-chat/internal/bot"
	"github.com/tigersoldier/pi-gateway/protocol"
)

const maxImageBytes = 5 << 20

// File is the subset of Slack file metadata needed to identify and read
// attachments. Event payloads can contain only an ID (including delayed Slack
// Connect shares), so files.info remains authoritative for the URL and MIME type.
type File struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	MIMEType    string `json:"mimetype"`
	Size        int64  `json:"size"`
	URLDownload string `json:"url_private_download"`
	URLPrivate  string `json:"url_private"`
}

func attachments(files []File) []bot.Attachment {
	out := make([]bot.Attachment, 0, len(files))
	for _, f := range files {
		name := f.Name
		if name == "" {
			name = f.Title
		}
		out = append(out, bot.Attachment{ID: f.ID, Name: name})
	}
	return out
}

func supportedImage(mime string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// fileURL prevents sending the bot token to arbitrary URLs or following a
// redirect into the local network. Restrict ports as well as names: Slack's
// private file URLs use HTTPS on the default port.
func fileURL(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	switch u.Hostname() {
	case "files.slack.com", "files-origin.slack.com":
		return true
	}
	return false
}

// CanReadAttachment reports that this Slack app surface can read files from its
// channels.
func (p *Platform) CanReadAttachment(_ string) bool { return true }

// OpenAttachment implements bot.AttachmentReader. Supported images become
// native pi image content; every other file streams to the caller, which owns
// storing it. Private URLs and tokens never enter the core or prompt.
func (p *Platform) OpenAttachment(ctx context.Context, _ string, file bot.Attachment) (bot.AttachmentContent, error) {
	return p.api.OpenAttachment(ctx, file.ID)
}

func (a *API) fileInfo(ctx context.Context, id string) (File, error) {
	if id == "" {
		return File{}, errors.New("attachment has no file ID")
	}
	var out struct {
		File File `json:"file"`
	}
	if err := a.call(ctx, "files.info", map[string]any{"file": id}, &out); err != nil {
		if IsCode(err, "missing_scope") {
			return File{}, errors.New("Slack needs files:read; reinstall the app with that scope")
		}
		return File{}, err
	}
	return out.File, nil
}

// ReadImage keeps the image-only API used by the adapter's image tests and by
// callers that already know they want native image content.
func (a *API) ReadImage(ctx context.Context, id string) (protocol.ImageContent, error) {
	f, err := a.fileInfo(ctx, id)
	if err != nil {
		return protocol.ImageContent{}, err
	}
	return a.readImageFile(ctx, f)
}

func (a *API) readImageFile(ctx context.Context, f File) (protocol.ImageContent, error) {
	if f.MIMEType != "" && !supportedImage(f.MIMEType) {
		return protocol.ImageContent{}, errors.New("unsupported attachment; send PNG, JPEG, GIF or WebP")
	}
	if f.Size > maxImageBytes {
		return protocol.ImageContent{}, errors.New("image exceeds the 5 MiB limit")
	}
	resp, err := a.openDownload(ctx, f, "image")
	if err != nil {
		return protocol.ImageContent{}, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxImageBytes {
		return protocol.ImageContent{}, errors.New("image exceeds the 5 MiB limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return protocol.ImageContent{}, ctx.Err()
		}
		return protocol.ImageContent{}, errors.New("cannot read the Slack image download")
	}
	if len(data) > maxImageBytes {
		return protocol.ImageContent{}, errors.New("image exceeds the 5 MiB limit")
	}
	mime := http.DetectContentType(data)
	if !supportedImage(mime) {
		// Slack can return an HTML sign-in page with HTTP 200. Sending that to
		// the model as an image would hide the actual authentication failure.
		return protocol.ImageContent{}, errors.New("download is not a supported image (possibly a Slack sign-in page)")
	}
	return protocol.NewImage(data, mime), nil
}

// OpenAttachment resolves a Slack file and returns either native image content
// or a bounded stream of the raw file bytes. The caller enforces its own file
// size and turn budgets while reading Body.
func (a *API) OpenAttachment(ctx context.Context, id string) (bot.AttachmentContent, error) {
	f, err := a.fileInfo(ctx, id)
	if err != nil {
		return bot.AttachmentContent{}, err
	}
	if f.MIMEType != "" && supportedImage(f.MIMEType) {
		img, err := a.readImageFile(ctx, f)
		if err != nil {
			return bot.AttachmentContent{}, err
		}
		return bot.AttachmentContent{MIMEType: img.MIMEType, Size: int64(len(img.Data)), Image: &img}, nil
	}

	resp, err := a.openDownload(ctx, f, "file")
	if err != nil {
		return bot.AttachmentContent{}, err
	}
	br := bufio.NewReader(resp.Body)
	peek, peekErr := br.Peek(512)
	if peekErr != nil && !errors.Is(peekErr, io.EOF) && !errors.Is(peekErr, bufio.ErrBufferFull) {
		_ = resp.Body.Close()
		if ctx.Err() != nil {
			return bot.AttachmentContent{}, ctx.Err()
		}
		return bot.AttachmentContent{}, errors.New("cannot read the Slack file download")
	}
	detected := http.DetectContentType(peek)

	// A file whose metadata omitted the MIME type may still be a supported
	// image. Detect it from the bytes so it keeps the native image path.
	if f.MIMEType == "" && supportedImage(detected) {
		if f.Size > maxImageBytes {
			_ = resp.Body.Close()
			return bot.AttachmentContent{}, errors.New("image exceeds the 5 MiB limit")
		}
		data, readErr := io.ReadAll(io.LimitReader(br, maxImageBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return bot.AttachmentContent{}, ctx.Err()
			}
			return bot.AttachmentContent{}, errors.New("cannot read the Slack image download")
		}
		if len(data) > maxImageBytes {
			return bot.AttachmentContent{}, errors.New("image exceeds the 5 MiB limit")
		}
		mime := http.DetectContentType(data)
		if !supportedImage(mime) {
			return bot.AttachmentContent{}, errors.New("download is not a supported image (possibly a Slack sign-in page)")
		}
		img := protocol.NewImage(data, mime)
		return bot.AttachmentContent{MIMEType: mime, Size: int64(len(data)), Image: &img}, nil
	}

	if looksLikeSignInPage(f, detected) {
		_ = resp.Body.Close()
		return bot.AttachmentContent{}, errors.New("Slack file download returned HTML (possibly a Slack sign-in page)")
	}

	body := &readerCloser{Reader: br, Closer: resp.Body}
	mime := strings.TrimSpace(f.MIMEType)
	if mime == "" {
		mime = detected
	}
	return bot.AttachmentContent{MIMEType: mime, Size: f.Size, Body: body}, nil
}

// openDownload authenticates to Slack's private file host, refuses untrusted
// hosts and redirects, and returns a successful response for the caller to read
// and close.
func (a *API) openDownload(ctx context.Context, f File, noun string) (*http.Response, error) {
	rawURL := f.URLDownload
	if rawURL == "" {
		rawURL = f.URLPrivate
	}
	u, err := url.Parse(rawURL)
	if err != nil || !fileURL(u) {
		return nil, fmt.Errorf("attachment has no trusted Slack download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("cannot build the Slack %s download request", noun)
	}
	req.Header.Set("Authorization", "Bearer "+a.token)

	// Copy the client, not its transport: downloads share connection pooling but
	// must never change the redirect policy of concurrent Web API calls. Clear
	// the Web API timeout: the request context governs the whole response body,
	// including a large file streamed after OpenAttachment returns.
	client := *a.http
	client.Timeout = 0
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !fileURL(req.URL) {
			return fmt.Errorf("untrusted %s redirect", noun)
		}
		// net/http may forward sensitive headers to subdomains; our smaller
		// allowlist makes this explicit rather than trusting that default.
		req.Header.Set("Authorization", "Bearer "+a.token)
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		// net/http errors include the private URL. Keep it out of logs/prompts.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("Slack %s download failed (network error or untrusted redirect)", noun)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("Slack %s download returned HTTP %d", noun, resp.StatusCode)
	}
	return resp, nil
}

func looksLikeSignInPage(f File, detected string) bool {
	if !strings.HasPrefix(detected, "text/html") {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(f.MIMEType)), "text/html") {
		return false
	}
	name := f.Name
	if name == "" {
		name = f.Title
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".htm":
		return false
	}
	return true
}

type readerCloser struct {
	io.Reader
	io.Closer
}
