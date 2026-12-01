package modelhub

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestUnavailableNoResponseIsNotReportedAs502 回归：端点「一次 HTTP 响应都没拿到」
// （对端直接掐断连接，如 4MB 请求体上限 destroy socket、或连接被重置）时，
// failCodes 里的 502 是 relayLoop 的兜底值，不能对客户端声称「所有端点均返回
// HTTP 502」——那会把「对端掐断连接」误报成上游真的回了 502（真实事故：旧对话
// 请求体超过下游入口 4MB 上限，面板条目显示「所有端点均返回 HTTP 502」）。
func TestUnavailableNoResponseIsNotReportedAs502(t *testing.T) {
	// 接受连接、读完请求后不回任何响应直接关闭：客户端侧是 EOF/connection reset。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			_ = conn.Close()
		}
	}()
	upstreamURL := "http://" + ln.Addr().String()

	service := newOpenAIService(t)
	wC := httptest.NewRecorder()
	body := fmt.Sprintf(`{"name":"Cut","baseUrl":%q,"apiKey":"k","skipVerify":true}`, upstreamURL)
	rC, _ := http.NewRequest("POST", "/api/modelhub/endpoints", strings.NewReader(body))
	service.ServeHTTP(wC, rC)
	if wC.Code != http.StatusOK {
		t.Fatalf("create endpoint status = %d body=%s", wC.Code, wC.Body.String())
	}
	var out struct {
		Endpoint Endpoint `json:"endpoint"`
	}
	mustDecode(t, wC.Body.String(), &out)

	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE modelhub_endpoints SET models = ? WHERE id = ?`, `["gpt-4"]`, out.Endpoint.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	service.invalidateRouteCache()

	w := httptest.NewRecorder()
	r, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{
		"model": "gpt-4",
		"messages": [{"role":"user","content":"hello"}]
	}`))
	service.ServeHTTP(w, r)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no HTTP response from upstream should surface 503, got code=%d body=%s", w.Code, w.Body.String())
	}
	payload := w.Body.String()
	if strings.Contains(payload, "所有端点均返回 HTTP 502") {
		t.Fatalf("client must not be told the upstream returned 502: body=%s", payload)
	}
	if !strings.Contains(payload, "上游未返回 HTTP 响应") {
		t.Fatalf("error body should state no HTTP response was received, got=%s", payload)
	}
	if !strings.Contains(payload, "网关无可用渠道") {
		t.Fatalf("error body should still explain gateway exhaustion, got=%s", payload)
	}

	// 调用日志同样不得记录「所有端点均返回 HTTP 502」，应记录未拿到响应的真实原因。
	service.flushAnalyticsQueue(5 * time.Second)
	logsW := httptest.NewRecorder()
	logsR, _ := http.NewRequest("GET", "/api/modelhub/analytics/logs?page=1&pageSize=5", nil)
	service.ServeHTTP(logsW, logsR)
	if strings.Contains(logsW.Body.String(), "所有端点均返回 HTTP 502") {
		t.Fatalf("analytics log should not claim upstream returned 502, got=%s", logsW.Body.String())
	}
	if !strings.Contains(logsW.Body.String(), "上游未返回 HTTP 响应") {
		t.Fatalf("analytics log should carry the no-response root cause, got=%s", logsW.Body.String())
	}
}

// TestUnavailableTrue502StillReportedAs502 反例保护：上游真的返回 502 时，
// 文案仍应是「所有端点均返回 HTTP 502」（noResponse 为 false 不能误伤）。
func TestUnavailableTrue502StillReportedAs502(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"error":{"message":"upstream is sick"}}`))
	}))
	defer upstream.Close()

	service := newOpenAIService(t)
	wC := httptest.NewRecorder()
	body := fmt.Sprintf(`{"name":"Bad","baseUrl":%q,"apiKey":"k","skipVerify":true}`, upstream.URL)
	rC, _ := http.NewRequest("POST", "/api/modelhub/endpoints", strings.NewReader(body))
	service.ServeHTTP(wC, rC)
	if wC.Code != http.StatusOK {
		t.Fatalf("create endpoint status = %d body=%s", wC.Code, wC.Body.String())
	}
	var out struct {
		Endpoint Endpoint `json:"endpoint"`
	}
	mustDecode(t, wC.Body.String(), &out)

	db, err := service.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE modelhub_endpoints SET models = ? WHERE id = ?`, `["gpt-4"]`, out.Endpoint.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	service.invalidateRouteCache()

	w := httptest.NewRecorder()
	r, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{
		"model": "gpt-4",
		"messages": [{"role":"user","content":"hello"}]
	}`))
	service.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("real upstream 502 should be passed through, got code=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "所有端点均返回 HTTP 502") {
		t.Fatalf("real upstream 502 must keep the HTTP-N wording, got=%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "upstream is sick") {
		t.Fatalf("real upstream 502 must still carry upstream detail, got=%s", w.Body.String())
	}
}
