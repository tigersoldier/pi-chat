package slack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/tigersoldier/pi-chat/internal/bot"
)

var errUploadRedirect = errors.New("Slack file upload redirects are not allowed")

// UploadOutboundFiles implements bot.OutboundUploader for the installed-app
// surface. The bot token carries files:write; no other surface implements this
// yet.
func (p *Platform) UploadOutboundFiles(ctx context.Context, t bot.Thread, files []bot.OutboundFile) error {
	return p.api.UploadFiles(ctx, t.Channel, t.ThreadTS, files)
}

// UploadFiles uploads each staged file with Slack's external upload sequence
// and shares them in one thread message. Slack credentials never go to the
// upload URL: it is a pre-authorized Slack file host.
func (a *API) UploadFiles(ctx context.Context, channel, threadTS string, files []bot.OutboundFile) error {
	if channel == "" {
		return errors.New("Slack file upload needs a channel")
	}
	if len(files) == 0 {
		return nil
	}
	type completedFile struct {
		ID    string `json:"id"`
		Title string `json:"title,omitempty"`
	}
	ids := make([]completedFile, 0, len(files))
	var captions []string
	for _, file := range files {
		if file.Path == "" || file.Name == "" {
			return errors.New("staged upload file is missing its path or name")
		}
		info, err := os.Stat(file.Path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("staged file %q is unavailable", file.Name)
		}
		var start struct {
			UploadURL string `json:"upload_url"`
			FileID    string `json:"file_id"`
		}
		if err := a.call(ctx, "files.getUploadURLExternal", map[string]any{
			"filename": file.Name,
			"length":   info.Size(),
		}, &start); err != nil {
			if IsCode(err, "missing_scope") {
				return errors.New("Slack needs files:write; reinstall the app with that scope")
			}
			return fmt.Errorf("get upload URL for %q: %w", file.Name, err)
		}
		if start.UploadURL == "" || start.FileID == "" {
			return fmt.Errorf("Slack returned an incomplete upload ticket for %q", file.Name)
		}
		if err := a.uploadFileBytes(ctx, start.UploadURL, file.Path, info.Size()); err != nil {
			return fmt.Errorf("upload %q: %w", file.Name, err)
		}
		ids = append(ids, completedFile{ID: start.FileID, Title: file.Name})
		if caption := strings.TrimSpace(file.Caption); caption != "" {
			captions = append(captions, caption)
		}
	}
	params := map[string]any{
		"files":      ids,
		"channel_id": channel,
	}
	if threadTS != "" {
		params["thread_ts"] = threadTS
	}
	if len(captions) > 0 {
		comment := strings.Join(captions, "\n")
		if runes := []rune(comment); len(runes) > 3900 {
			comment = string(runes[:3900])
		}
		params["initial_comment"] = comment
	}
	if err := a.call(ctx, "files.completeUploadExternal", params, nil); err != nil {
		if IsCode(err, "missing_scope") {
			return errors.New("Slack needs files:write; reinstall the app with that scope")
		}
		return fmt.Errorf("share uploaded files: %w", err)
	}
	return nil
}

func (a *API) uploadFileBytes(ctx context.Context, rawURL, path string, size int64) error {
	u, err := url.Parse(rawURL)
	if err != nil || !slackUploadURL(u) {
		return errors.New("Slack returned an untrusted upload URL")
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("the staged file could not be opened")
	}
	defer file.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), file)
	if err != nil {
		return errors.New("could not build the upload request")
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")

	// Never send the bot token or session cookie to the external upload URL.
	// Clear the Web API timeout so the request context governs a large file.
	// A redirected POST cannot replay this file body safely, so refuse redirects
	// outright instead of letting net/http turn it into a bodyless GET.
	client := *a.http
	client.Timeout = 0
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errUploadRedirect
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errUploadRedirect) {
			return errUploadRedirect
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Slack file upload failed (network error or untrusted redirect)")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Slack file upload returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func slackUploadURL(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "slack.com" || strings.HasSuffix(host, ".slack.com")
}
