package filebox

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/bitiful"
)

type blockingBitifulUploader struct {
	content   []byte
	exists    bool
	started   chan struct{}
	release   chan struct{}
	uploadErr error
	mu        sync.Mutex
	gotURL    string
	gotPath   string
}

func (f *blockingBitifulUploader) AgentFileExists(context.Context, string, string) (int64, bool, error) {
	return int64(len(f.content)), f.exists, nil
}

func (f *blockingBitifulUploader) OpenAgentFile(context.Context, string, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(f.content)), int64(len(f.content)), nil
}

func (f *blockingBitifulUploader) SupportsAgentFileUpload(string) bool { return true }

func (f *blockingBitifulUploader) UploadAgentFileToURL(ctx context.Context, serverID, remotePath, uploadURL string, timeout time.Duration) error {
	f.mu.Lock()
	f.gotURL = uploadURL
	f.gotPath = remotePath
	f.mu.Unlock()
	close(f.started)
	select {
	case <-f.release:
		return f.uploadErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestShareFromAgentBitifulReturnsBeforeUploadCompletes(t *testing.T) {
	service := newTestService(t, fakeAuth{ok: true})
	var presignQuery url.Values
	presignServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presignQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"get-url":"https://s3.example/get-stream","put-url":"https://s3.example/put-stream"}`))
	}))
	defer presignServer.Close()
	service.bitiful = bitiful.NewClient(presignServer.URL)

	uploader := &blockingBitifulUploader{
		content: []byte("streaming-bytes"),
		exists:  true,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	service.SetAgentFileSource(uploader)

	body := `{"serverId":"srv-1","remotePath":"/tmp/stream.bin","storageTarget":"bitiful"}`
	res := performFileboxRequest(service, http.MethodPost, "/api/filebox/share-from-agent", strings.NewReader(body), "application/json")
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	var payload struct {
		Success     bool   `json:"success"`
		Code        string `json:"code"`
		ShareURL    string `json:"shareUrl"`
		DirectURL   string `json:"directUrl"`
		StorageType string `json:"storageType"`
		Streaming   bool   `json:"streaming"`
		UploadState string `json:"uploadState"`
	}
	mustDecodeFilebox(t, res, &payload)
	if !payload.Success || payload.Code == "" || payload.StorageType != "bitiful" || !payload.Streaming || payload.UploadState != "uploading" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
	if !strings.HasPrefix(payload.ShareURL, "http") || !strings.Contains(payload.DirectURL, "/api/filebox/d/"+payload.Code) {
		t.Fatalf("unexpected links: %#v", payload)
	}
	if got := presignQuery.Get("content-length"); got != "15" {
		t.Fatalf("content-length=%q", got)
	}
	if got := presignQuery.Get("no-wait"); got != "5" {
		t.Fatalf("no-wait=%q", got)
	}
	if got := presignQuery.Get("expire"); got != "1800" {
		t.Fatalf("expire=%q", got)
	}

	select {
	case <-uploader.started:
	case <-time.After(2 * time.Second):
		t.Fatal("source agent upload did not start")
	}
	uploader.mu.Lock()
	gotURL, gotPath := uploader.gotURL, uploader.gotPath
	uploader.mu.Unlock()
	if gotURL != "https://s3.example/put-stream" || gotPath != "/tmp/stream.bin" {
		t.Fatalf("upload args url=%q path=%q", gotURL, gotPath)
	}

	// 上传仍被阻塞时下载端点已经可以 302 到 Bitiful，实现边传边下。
	dl := performFileboxRequest(service, http.MethodGet, "/api/filebox/d/"+payload.Code, nil, "")
	if dl.Code != http.StatusFound {
		t.Fatalf("download status=%d body=%s", dl.Code, dl.Body.String())
	}
	if loc := dl.Header().Get("Location"); loc != "https://s3.example/get-stream" {
		t.Fatalf("redirect location=%q", loc)
	}

	close(uploader.release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		entry, err := service.GetEntry(context.Background(), payload.Code, true)
		if err != nil || entry == nil {
			t.Fatalf("load entry: %v", err)
		}
		if state, _ := entry.Metadata["bitifulUploadState"].(string); state == "completed" {
			if entry.StorageType != "bitiful" || entry.MaxDownloads != 2 {
				t.Fatalf("unexpected entry: %#v", entry)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upload state did not become completed: %#v", entry.Metadata)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestShareFromAgentBitifulRejectsBurnAfterReading(t *testing.T) {
	service := newTestService(t, fakeAuth{ok: true})
	service.bitiful = bitiful.NewClient("http://127.0.0.1:1")
	service.SetAgentFileSource(&fakeAgentDirectUploader{content: []byte("x"), exists: true})

	body := `{"serverId":"srv-1","remotePath":"/tmp/a.bin","storageTarget":"bitiful","burn_after_reading":true}`
	res := performFileboxRequest(service, http.MethodPost, "/api/filebox/share-from-agent", strings.NewReader(body), "application/json")
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "burn_after_reading") {
		t.Fatalf("expected 400 burn rejection, got %d body=%s", res.Code, res.Body.String())
	}
}

func TestShareFromAgentBitifulRejectsTooLongExpiry(t *testing.T) {
	service := newTestService(t, fakeAuth{ok: true})
	service.bitiful = bitiful.NewClient("http://127.0.0.1:1")
	service.SetAgentFileSource(&fakeAgentDirectUploader{content: []byte("x"), exists: true})

	body := `{"serverId":"srv-1","remotePath":"/tmp/a.bin","storageTarget":"bitiful","expiry":"1"}`
	res := performFileboxRequest(service, http.MethodPost, "/api/filebox/share-from-agent", strings.NewReader(body), "application/json")
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "at most 0.5 hours") {
		t.Fatalf("expected 400 expiry limit, got %d body=%s", res.Code, res.Body.String())
	}
}
