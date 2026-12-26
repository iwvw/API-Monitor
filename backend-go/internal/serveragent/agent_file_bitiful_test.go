package serveragent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/bitiful"
)

func TestCopyAgentFileViaBitifulUsesSourceUploadAndTargetFetch(t *testing.T) {
	service, _ := testService(t)

	var presignQuery url.Values
	presignServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presignQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"get-url":"https://s3.example/get","put-url":"https://s3.example/put"}`))
	}))
	defer presignServer.Close()
	service.bitiful = bitiful.NewClient(presignServer.URL)

	var mu sync.Mutex
	var uploadURL, fetchURL, fetchPath string
	var fetchRealPath bool
	var renameOld, renameNew string
	source := &taskReplySocket{t: t, service: service, reply: func(taskType int, data string) string {
		switch taskType {
		case agentFileStatTask:
			return `{"isFile":true,"size":10}`
		case agentFileUploadToURLTask:
			var payload map[string]interface{}
			t.Helper()
			if err := json.Unmarshal([]byte(data), &payload); err != nil {
				t.Fatalf("decode upload payload: %v", err)
			}
			mu.Lock()
			uploadURL, _ = payload["url"].(string)
			mu.Unlock()
			if _, hasRealPath := payload["realPath"]; hasRealPath {
				t.Fatalf("source upload must stay in sandbox mode: %s", data)
			}
			return `{"success":true,"status":200,"size":10}`
		default:
			t.Fatalf("unexpected source task %d", taskType)
			return ""
		}
	}}
	target := &taskReplySocket{t: t, service: service, reply: func(taskType int, data string) string {
		var payload map[string]interface{}
		_ = json.Unmarshal([]byte(data), &payload)
		switch taskType {
		case agentFileFetchURLTask:
			mu.Lock()
			fetchURL, _ = payload["url"].(string)
			fetchPath, _ = payload["path"].(string)
			fetchRealPath, _ = payload["realPath"].(bool)
			mu.Unlock()
			return `{"success":true,"status":200,"size":10,"path":"/dest.bin","realPath":"/real/dest.bin"}`
		case agentFileStatTask:
			return `{"isFile":true,"size":10}`
		case agentFileRenameTask:
			mu.Lock()
			renameOld, _ = payload["oldPath"].(string)
			renameNew, _ = payload["newPath"].(string)
			mu.Unlock()
			return "renamed"
		default:
			t.Fatalf("unexpected target task %d", taskType)
			return ""
		}
	}}
	service.registry.Register("src-host", source)
	service.registry.Register("dst-host", target)

	files, written, err := service.CopyAgentPathEx(
		context.Background(),
		"src-host", "/data/report.bin",
		"dst-host", "/backup/report.bin",
		AgentCopyOptions{TargetRealPath: true, Transport: "bitiful"},
		30*time.Minute,
	)
	if err != nil {
		t.Fatalf("CopyAgentPathEx err: %v", err)
	}
	if files != 1 || written != 10 {
		t.Fatalf("files=%d written=%d", files, written)
	}
	if got := presignQuery.Get("content-length"); got != "10" {
		t.Fatalf("content-length=%q", got)
	}
	if got := presignQuery.Get("no-wait"); got != "5" {
		t.Fatalf("no-wait=%q", got)
	}
	if got := presignQuery.Get("max-requests"); got != "2" {
		t.Fatalf("max-requests=%q", got)
	}
	if got := presignQuery.Get("expire"); got != "1800" {
		t.Fatalf("expire=%q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if uploadURL != "https://s3.example/put" {
		t.Fatalf("source upload url=%q", uploadURL)
	}
	if fetchURL != "https://s3.example/get" || !fetchRealPath {
		t.Fatalf("target fetch url=%q realPath=%v", fetchURL, fetchRealPath)
	}
	if !strings.Contains(fetchPath, ".apitmp.") || renameOld != fetchPath || renameNew != "/backup/report.bin" {
		t.Fatalf("temp path=%q rename=%q -> %q", fetchPath, renameOld, renameNew)
	}
}

func TestCopyAgentFileViaBitifulRejectsRealPathAndDirectory(t *testing.T) {
	service, _ := testService(t)
	service.bitiful = bitiful.NewClient("http://127.0.0.1:1")

	if _, _, err := service.CopyAgentPathEx(context.Background(),
		"src-host", "/real/a.bin", "dst-host", "/dest.bin",
		AgentCopyOptions{SourceRealPath: true, Transport: "bitiful"}, time.Minute); err == nil || !strings.Contains(err.Error(), "sourceRealPath=false") {
		t.Fatalf("expected sourceRealPath rejection, got %v", err)
	}

	source := &taskReplySocket{t: t, service: service, reply: func(taskType int, data string) string {
		return `{"isDirectory":true}`
	}}
	service.registry.Register("src-dir", source)
	service.registry.Register("dst-dir", &taskReplySocket{t: t, service: service})
	if _, _, err := service.CopyAgentPathEx(context.Background(),
		"src-dir", "/dir", "dst-dir", "/dest", AgentCopyOptions{Transport: "bitiful"}, time.Minute); err == nil || !strings.Contains(err.Error(), "单文件") {
		t.Fatalf("expected directory rejection, got %v", err)
	}
}
