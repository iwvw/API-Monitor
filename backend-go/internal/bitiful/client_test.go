package bitiful

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPresignBuildsSimulTransferRequest(t *testing.T) {
	var gotQuery url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/presigned-url" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"get-url":"https://s3.example/get?x=1","put-url":"https://s3.example/put?x=2"}`))
	}))
	defer server.Close()

	client := NewClient(server.URL)
	result, err := client.PresignForFile(context.Background(), "release notes (1).bin", 4096, DefaultExpireSeconds, DefaultMaxRequests)
	if err != nil {
		t.Fatalf("PresignForFile err: %v", err)
	}
	if result.GetURL != "https://s3.example/get?x=1" || result.PutURL != "https://s3.example/put?x=2" {
		t.Fatalf("unexpected urls: %#v", result)
	}
	for key, want := range map[string]string{
		"content-length": "4096",
		"no-wait":        "5",
		"max-requests":   "2",
		"expire":         "1800",
		"limit-rate":     "5242880",
		"force-download": "true",
	} {
		if got := gotQuery.Get(key); got != want {
			t.Fatalf("query %s=%q want %q", key, got, want)
		}
	}
	key := gotQuery.Get("key")
	if !strings.HasPrefix(key, "api-monitor/") || !strings.HasSuffix(key, "-release-notes-1-.bin") {
		t.Fatalf("unexpected object key %q", key)
	}
}

func TestPresignRejectsInvalidFileSizeAndResponse(t *testing.T) {
	client := NewClient("http://127.0.0.1:1")
	if _, err := client.Presign(context.Background(), PresignOptions{Key: "k", ContentLength: 0}); err == nil {
		t.Fatal("zero content-length should be rejected")
	}
	if _, err := client.Presign(context.Background(), PresignOptions{Key: "k", ContentLength: MaxFileSize + 1}); err == nil {
		t.Fatal("oversized file should be rejected")
	}
	if _, err := client.Presign(context.Background(), PresignOptions{Key: "k", ContentLength: 1, LimitRateBytesPerSec: 10}); err == nil {
		t.Fatal("limit-rate below 1024 should be rejected")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad key"))
	}))
	defer server.Close()
	client = NewClient(server.URL)
	if _, err := client.Presign(context.Background(), PresignOptions{Key: "k", ContentLength: 1}); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 error, got %v", err)
	}

	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"get-url":"not-a-url","put-url":"https://s3.example/put"}`))
	}))
	defer server2.Close()
	client = NewClient(server2.URL)
	if _, err := client.Presign(context.Background(), PresignOptions{Key: "k", ContentLength: 1}); err == nil {
		t.Fatal("invalid get-url should be rejected")
	}
}

func TestNewObjectKeySanitizesFilename(t *testing.T) {
	key := NewObjectKey(`C:\secret\..\报告 (final).pdf`)
	if strings.Contains(key, "\\") || strings.Contains(key, "..") || strings.Contains(key, " ") {
		t.Fatalf("key not sanitized: %q", key)
	}
	if !strings.HasPrefix(key, "api-monitor/") || !strings.HasSuffix(key, ".pdf") {
		t.Fatalf("unexpected key: %q", key)
	}
}
