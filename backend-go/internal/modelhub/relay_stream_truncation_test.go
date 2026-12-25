package modelhub

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func createStreamEndpoint(t *testing.T, service *Service, upstreamURL string) string {
	t.Helper()
	w := httptest.NewRecorder()
	r, _ := http.NewRequest("POST", "/api/modelhub/endpoints", strings.NewReader(fmt.Sprintf(`{"name":"Stream Mock","baseUrl":"%s","apiKey":"k","skipVerify":true}`, upstreamURL)))
	service.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("create endpoint status = %d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		Success  bool     `json:"success"`
		Endpoint Endpoint `json:"endpoint"`
	}
	mustDecode(t, w.Body.String(), &created)
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE modelhub_endpoints SET models = ? WHERE id = ?`, `["gpt-4"]`, created.Endpoint.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	service.invalidateRouteCache()
	return created.Endpoint.ID
}

func latestStreamAnalytics(t *testing.T, service *Service, route string) (sql.NullString, sql.NullString) {
	t.Helper()
	service.flushAnalyticsQueue(5 * time.Second)
	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var kind, message sql.NullString
	if err := db.QueryRow(`SELECT error_kind, error_message FROM modelhub_gateway_analytics WHERE route = ? AND stream = 1 ORDER BY rowid DESC LIMIT 1`, route).Scan(&kind, &message); err != nil {
		t.Fatal(err)
	}
	return kind, message
}

func TestChatStreamTruncatedRecordsAnalyticsError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"))
	}))
	defer upstream.Close()

	service := newOpenAIService(t)
	createStreamEndpoint(t, service, upstream.URL)

	w := httptest.NewRecorder()
	r, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}],"stream":true}`))
	service.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("expected synthetic [DONE], got body=%s", w.Body.String())
	}

	kind, message := latestStreamAnalytics(t, service, "chat.completions")
	if kind.String != "upstream" {
		t.Fatalf("error_kind = %q, want upstream", kind.String)
	}
	if !strings.Contains(message.String, "without finish_reason") {
		t.Fatalf("error_message = %q", message.String)
	}
}

func TestChatStreamCompletedHasNoAnalyticsError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()

	service := newOpenAIService(t)
	createStreamEndpoint(t, service, upstream.URL)

	w := httptest.NewRecorder()
	r, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}],"stream":true}`))
	service.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}

	kind, message := latestStreamAnalytics(t, service, "chat.completions")
	if kind.Valid && kind.String != "" {
		t.Fatalf("completed stream should not persist error, got kind=%q message=%q", kind.String, message.String)
	}
}
