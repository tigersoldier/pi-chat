package slack

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOpenAttachmentStreamsNonImageBytes(t *testing.T) {
	data := []byte("%PDF-1.4 example bytes")
	api, _ := imageAPI(t, `{"mimetype":"application/pdf","name":"report.pdf","size":23,"url_private_download":"https://files.slack.com/private/report"}`,
		func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer xoxb-test" {
				t.Errorf("missing auth on file download: %q", r.Header.Get("Authorization"))
			}
			return imageResponse(http.StatusOK, data), nil
		})
	got, err := api.OpenAttachment(context.Background(), "F1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Image != nil || got.Body == nil || got.MIMEType != "application/pdf" || got.Size != 23 {
		t.Fatalf("attachment content = %+v", got)
	}
	body, err := io.ReadAll(got.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := got.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, data) {
		t.Fatalf("file bytes = %q, want %q", body, data)
	}
}

func TestOpenAttachmentTreatsEmptyMIMETypeImageAsNativeImage(t *testing.T) {
	data := tinyPNG(t)
	api, _ := imageAPI(t, `{"url_private":"https://files.slack.com/private/image"}`,
		func(*http.Request) (*http.Response, error) { return imageResponse(http.StatusOK, data), nil })
	got, err := api.OpenAttachment(context.Background(), "F1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Image == nil || got.Body != nil || got.MIMEType != "image/png" || got.Image.MIMEType != "image/png" {
		t.Fatalf("image attachment = %+v", got)
	}
}

func TestOpenAttachmentKeepsUnsupportedImageTypesAsFiles(t *testing.T) {
	data := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>")
	api, _ := imageAPI(t, `{"mimetype":"image/svg+xml","name":"diagram.svg","url_private":"https://files.slack.com/private/svg"}`,
		func(*http.Request) (*http.Response, error) { return imageResponse(http.StatusOK, data), nil })
	got, err := api.OpenAttachment(context.Background(), "F1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Image != nil || got.Body == nil || got.MIMEType != "image/svg+xml" {
		t.Fatalf("SVG attachment = %+v", got)
	}
	body, err := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("SVG bytes = %q, %v", body, err)
	}
}

func TestOpenAttachmentRejectsSignInHTMLForNonHTMLFile(t *testing.T) {
	api, _ := imageAPI(t, `{"mimetype":"application/pdf","name":"report.pdf","url_private":"https://files.slack.com/private/report"}`,
		func(*http.Request) (*http.Response, error) {
			return imageResponse(http.StatusOK, []byte("<html>Sign in to Slack</html>")), nil
		})
	_, err := api.OpenAttachment(context.Background(), "F1")
	if err == nil || !strings.Contains(err.Error(), "HTML") {
		t.Fatalf("sign-in page accepted as a file: %v", err)
	}
}

func TestOpenDownloadClearsTheWebAPIClientTimeout(t *testing.T) {
	api := NewAPI("xoxb-test", discardLogger())
	api.http.Timeout = 5 * time.Millisecond
	data := bytes.Repeat([]byte{'x'}, 8192)
	api.http.Transport = imageTransport(func(r *http.Request) (*http.Response, error) {
		body := &ctxBoundSlackBody{ctx: r.Context(), reader: bytes.NewReader(data)}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body,
			ContentLength: int64(len(data))}, nil
	})
	resp, err := api.openDownload(context.Background(), File{
		MIMEType: "application/octet-stream", Name: "blob.bin",
		URLPrivate: "https://files.slack.com/private/blob",
	}, "file")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(20 * time.Millisecond)
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("download body was cut off by the Web API timeout: len=%d err=%v", len(got), err)
	}
}

type ctxBoundSlackBody struct {
	ctx    context.Context
	reader *bytes.Reader
}

func (b *ctxBoundSlackBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.reader.Read(p)
}

func (b *ctxBoundSlackBody) Close() error { return nil }

func TestOpenAttachmentAllowsUploadedHTML(t *testing.T) {
	data := []byte("<html><body>hello</body></html>")
	api, _ := imageAPI(t, `{"mimetype":"text/html","name":"notes.html","url_private":"https://files.slack.com/private/html"}`,
		func(*http.Request) (*http.Response, error) { return imageResponse(http.StatusOK, data), nil })
	got, err := api.OpenAttachment(context.Background(), "F1")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("HTML upload bytes = %q, %v", body, err)
	}
}
