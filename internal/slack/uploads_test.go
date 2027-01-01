package slack

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tigersoldier/pi-chat/internal/bot"
)

func stagedUploadFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func formParams(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	params, err := url.ParseQuery(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return params
}

func uploadAPI(t *testing.T, handle imageTransport) *API {
	t.Helper()
	api := NewAPI("xoxb-test", discardLogger(), WithBaseURL("https://slack.com/api"))
	api.http.Transport = handle
	return api
}

func TestUploadOutboundFilesUsesExternalUploadFlow(t *testing.T) {
	data := "hello upload"
	path := stagedUploadFile(t, data)
	var uploads, completeCalls, ticketCalls int
	api := uploadAPI(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "slack.com" && r.URL.Path == "/api/files.getUploadURLExternal":
			ticketCalls++
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer xoxb-test" {
				t.Errorf("ticket request = %s auth=%q", r.Method, r.Header.Get("Authorization"))
			}
			params := formParams(t, r)
			if params.Get("filename") != "report.txt" || params.Get("length") != "12" {
				t.Errorf("ticket params = %v", params)
			}
			return imageResponse(200, []byte(`{"ok":true,"upload_url":"https://files.slack.com/upload/v1/abc","file_id":"F123"}`)), nil
		case r.URL.Host == "files.slack.com" && r.URL.Path == "/upload/v1/abc":
			uploads++
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("upload request = %s content-type=%q", r.Method, r.Header.Get("Content-Type"))
			}
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Errorf("Slack credentials leaked to upload URL: auth=%q cookie=%q",
					r.Header.Get("Authorization"), r.Header.Get("Cookie"))
			}
			body, _ := io.ReadAll(r.Body)
			if string(body) != data {
				t.Errorf("uploaded bytes = %q, want %q", body, data)
			}
			return imageResponse(200, []byte("OK - 12")), nil
		case r.URL.Host == "slack.com" && r.URL.Path == "/api/files.completeUploadExternal":
			completeCalls++
			params := formParams(t, r)
			if params.Get("channel_id") != "C1" || params.Get("thread_ts") != "1.2" ||
				params.Get("initial_comment") != "Here is the report" {
				t.Errorf("complete params = %v", params)
			}
			var files []map[string]string
			if err := json.Unmarshal([]byte(params.Get("files")), &files); err != nil {
				t.Fatalf("files param %q: %v", params.Get("files"), err)
			}
			if len(files) != 1 || files[0]["id"] != "F123" || files[0]["title"] != "report.txt" {
				t.Errorf("completed files = %+v", files)
			}
			return imageResponse(200, []byte(`{"ok":true}`)), nil
		default:
			t.Errorf("unexpected request to %s", r.URL)
			return imageResponse(500, nil), nil
		}
	})
	err := api.UploadFiles(context.Background(), "C1", "1.2", []bot.OutboundFile{{
		Path: path, Name: "report.txt", MIMEType: "text/plain", Size: int64(len(data)), Caption: "Here is the report",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if ticketCalls != 1 || uploads != 1 || completeCalls != 1 {
		t.Fatalf("calls = ticket:%d upload:%d complete:%d", ticketCalls, uploads, completeCalls)
	}
}

func TestUploadOutboundFilesRejectsUntrustedUploadURL(t *testing.T) {
	path := stagedUploadFile(t, "data")
	api := uploadAPI(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/files.getUploadURLExternal" {
			return imageResponse(200, []byte(`{"ok":true,"upload_url":"https://evil.example/upload","file_id":"F1"}`)), nil
		}
		t.Errorf("unexpected request to %s", r.URL)
		return imageResponse(500, nil), nil
	})
	err := api.UploadFiles(context.Background(), "C1", "1.2", []bot.OutboundFile{{
		Path: path, Name: "a.txt", Size: 4,
	}})
	if err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("untrusted upload URL was accepted: %v", err)
	}
}

func TestUploadOutboundFilesExplainsMissingScope(t *testing.T) {
	path := stagedUploadFile(t, "data")
	api := uploadAPI(t, func(*http.Request) (*http.Response, error) {
		return imageResponse(200, []byte(`{"ok":false,"error":"missing_scope"}`)), nil
	})
	err := api.UploadFiles(context.Background(), "C1", "1.2", []bot.OutboundFile{{
		Path: path, Name: "a.txt", Size: 4,
	}})
	if err == nil || !strings.Contains(err.Error(), "files:write") {
		t.Fatalf("missing scope error = %v", err)
	}
}

func TestUploadOutboundFilesReportsUploadHTTPFailure(t *testing.T) {
	path := stagedUploadFile(t, "data")
	var completeCalls int
	api := uploadAPI(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/files.getUploadURLExternal":
			return imageResponse(200, []byte(`{"ok":true,"upload_url":"https://files.slack.com/upload/v1/abc","file_id":"F1"}`)), nil
		case "/upload/v1/abc":
			return imageResponse(500, nil), nil
		case "/api/files.completeUploadExternal":
			completeCalls++
		}
		return imageResponse(200, []byte(`{"ok":true}`)), nil
	})
	err := api.UploadFiles(context.Background(), "C1", "1.2", []bot.OutboundFile{{
		Path: path, Name: "a.txt", Size: 4,
	}})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || completeCalls != 0 {
		t.Fatalf("upload failure = %v, complete calls = %d", err, completeCalls)
	}
}

func TestUploadOutboundFilesRefusesUploadRedirect(t *testing.T) {
	path := stagedUploadFile(t, "data")
	var uploads, completes int
	api := uploadAPI(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/files.getUploadURLExternal":
			return imageResponse(200, []byte(`{"ok":true,"upload_url":"https://files.slack.com/upload/v1/abc","file_id":"F1"}`)), nil
		case "/upload/v1/abc":
			uploads++
			resp := imageResponse(302, nil)
			resp.Header.Set("Location", "https://files.slack.com/upload/v1/other")
			return resp, nil
		case "/api/files.completeUploadExternal":
			completes++
		}
		return imageResponse(200, []byte(`{"ok":true}`)), nil
	})
	err := api.UploadFiles(context.Background(), "C1", "1.2", []bot.OutboundFile{{
		Path: path, Name: "a.txt", Size: 4,
	}})
	if err == nil || !strings.Contains(err.Error(), "redirect") || uploads != 1 || completes != 0 {
		t.Fatalf("redirect handling: err=%v uploads=%d completes=%d", err, uploads, completes)
	}
}

func TestSlackUploadURLRestrictsSchemesHostsAndPorts(t *testing.T) {
	for _, raw := range []string{
		"http://files.slack.com/upload", "https://files.slack.com.evil.example/upload",
		"https://user:pass@files.slack.com/upload", "https://files.slack.com:8443/upload",
		"https://evil.example/upload", "file:///etc/passwd",
	} {
		u, err := url.Parse(raw)
		if err != nil || slackUploadURL(u) {
			t.Errorf("unexpected trusted upload URL: %q, %v", raw, err)
		}
	}
	for _, raw := range []string{
		"https://files.slack.com/upload/v1/abc", "https://slack.com/api/files.getUploadURLExternal",
	} {
		u, err := url.Parse(raw)
		if err != nil || !slackUploadURL(u) {
			t.Errorf("unexpected rejected upload URL: %q, %v", raw, err)
		}
	}
}
