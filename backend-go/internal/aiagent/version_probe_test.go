package aiagent

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

// versionProbeRuntime 是一个可配置响应体的 AgentRuntime mock：
// RoundTrip 按请求路径返回预置的 JSON（模拟主机 opencode 的 /api/info 或 /global/health）。
type versionProbeRuntime struct {
	online bool
	// 路径 -> 响应体（"" 表示该路径 404/失败）
	bodies map[string]string
	// 返回的状态码（默认 200）
	status int
	// lastRequest 记录最近一次经数据通道发出的探测请求，供鉴权断言。
	lastRequest AgentHTTPRequest
}

func (r *versionProbeRuntime) AgentOnline(string) bool { return r.online }

func (r *versionProbeRuntime) AgentSupportsAIAgentStream(string) bool { return true }

func (r *versionProbeRuntime) AgentSupportsLifecycle(string) bool { return false }

func (r *versionProbeRuntime) Probe(context.Context, string, string, int, []string) (ProbeResult, error) {
	return ProbeResult{ProcessRunning: true, PortListening: true, ListenerMatchesProcess: true}, nil
}

func (r *versionProbeRuntime) StartProcess(context.Context, string, LifecycleStartPayload) (LifecycleResult, error) {
	return LifecycleResult{}, nil
}

func (r *versionProbeRuntime) StopProcess(context.Context, string, string) (LifecycleResult, error) {
	return LifecycleResult{}, nil
}

func (r *versionProbeRuntime) ProcessStatus(context.Context, string, string) (LifecycleResult, error) {
	return LifecycleResult{}, nil
}

func (r *versionProbeRuntime) Diagnose(context.Context, string, string) (DiagnoseResult, error) {
	return DiagnoseResult{}, nil
}

func (r *versionProbeRuntime) RoundTrip(_ context.Context, _ string, _ int, req AgentHTTPRequest) (AgentHTTPResponse, error) {
	r.lastRequest = req
	body, ok := r.bodies[req.Path]
	if !ok {
		return AgentHTTPResponse{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	status := r.status
	if status == 0 {
		status = http.StatusOK
	}
	return AgentHTTPResponse{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (r *versionProbeRuntime) OpenStream(_ context.Context, _ string, _ int) (io.ReadWriteCloser, error) {
	c1, _ := net.Pipe()
	return c1, nil
}

func probeInstanceState(t *testing.T, provider string, bodies map[string]string) InstanceState {
	t.Helper()
	state, _ := probeInstanceStateWithRuntime(t, provider, bodies)
	return state
}

// probeInstanceStateWithRuntime 与 probeInstanceState 相同，但额外返回 mock runtime，
// 便于断言发出的探测请求（如 v2 必需 Basic 鉴权头）。
func probeInstanceStateWithRuntime(t *testing.T, provider string, bodies map[string]string) (InstanceState, *versionProbeRuntime) {
	t.Helper()
	service := newTestService(t)
	runtime := &versionProbeRuntime{online: true, bodies: bodies}
	service.SetAgentRuntime(runtime)
	ctx := context.Background()
	instance := Instance{
		ID:       "inst-1",
		ServerID: "srv-1",
		Provider: provider,
		Port:     4096,
	}
	// 先确认在线（Probe 返回在线），再触发版本探测
	return service.probeInstance(ctx, instance), runtime
}

func TestDetectProviderVersion_v2Matching(t *testing.T) {
	// opencode-v2 实例 + /api/info 返回 2.x → 版本匹配，详情展示完整版本号
	state, runtime := probeInstanceStateWithRuntime(t, "opencode-v2", map[string]string{
		"/api/info": `{"version":"2.0.28","pid":1}`,
	})
	if state.DetectedVersion != "2.0.28" {
		t.Fatalf("expected detected version 2.0.28, got %q", state.DetectedVersion)
	}
	if state.VersionMismatch {
		t.Fatalf("expected no mismatch for correctly-tagged v2 instance")
	}
	// v2 的 /api/* 强制 Basic 鉴权：不带实例凭据只会拿到 401，版本永远探测不到。
	wantAuth := BasicAuthHeader("inst-1")
	if got := runtime.lastRequest.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("expected Authorization %q, got %q", wantAuth, got)
	}
}

func TestDetectProviderVersion_v1Matching(t *testing.T) {
	// opencode (v1) 实例 + /global/health 返回 1.x → 版本匹配
	state, runtime := probeInstanceStateWithRuntime(t, "opencode", map[string]string{
		"/global/health": `{"healthy":true,"version":"1.18.34"}`,
	})
	if state.DetectedVersion != "1.18.34" {
		t.Fatalf("expected detected version 1.18.34, got %q", state.DetectedVersion)
	}
	if state.VersionMismatch {
		t.Fatalf("expected no mismatch for correctly-tagged v1 instance")
	}
	// v1 不要求鉴权，不应额外注入凭据。
	if got := runtime.lastRequest.Header.Get("Authorization"); got != "" {
		t.Fatalf("expected no Authorization header for v1 probe, got %q", got)
	}
}

func TestDetectProviderVersion_v2TaggedAsV1(t *testing.T) {
	// v2 实例被误标成 opencode (v1)：/api/info 返回 2.x → 版本不符，建议 opencode-v2
	state := probeInstanceState(t, "opencode", map[string]string{
		"/api/info": `{"version":"2.0.28"}`,
	})
	if !state.VersionMismatch {
		t.Fatalf("expected version mismatch")
	}
	if state.VersionSuggestion != "opencode-v2" {
		t.Fatalf("expected suggestion opencode-v2, got %q", state.VersionSuggestion)
	}
	if state.DetectedVersion != "2.0.28" {
		t.Fatalf("expected detected version 2.0.28, got %q", state.DetectedVersion)
	}
}

func TestDetectProviderVersion_v1TaggedAsV2(t *testing.T) {
	// v1 实例被误标成 opencode-v2：/global/health 返回 1.x → 版本不符，建议 opencode
	state := probeInstanceState(t, "opencode-v2", map[string]string{
		"/global/health": `{"healthy":true,"version":"1.18.34"}`,
	})
	if !state.VersionMismatch {
		t.Fatalf("expected version mismatch")
	}
	if state.VersionSuggestion != "opencode" {
		t.Fatalf("expected suggestion opencode, got %q", state.VersionSuggestion)
	}
	if state.DetectedVersion != "1.18.34" {
		t.Fatalf("expected detected version 1.18.34, got %q", state.DetectedVersion)
	}
}

func TestDetectProviderVersion_undetectable(t *testing.T) {
	// 两个端点都无法识别 → 版本探测为空，但实例仍保持在线
	state := probeInstanceState(t, "opencode", map[string]string{})
	if state.DetectedVersion != "" {
		t.Fatalf("expected empty detected version, got %q", state.DetectedVersion)
	}
	if state.VersionMismatch {
		t.Fatalf("expected no mismatch when version undetectable")
	}
	if !state.Online {
		t.Fatalf("expected instance to stay online when version undetectable")
	}
}
