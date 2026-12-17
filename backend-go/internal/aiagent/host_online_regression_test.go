package aiagent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// 回归：实例期望状态为 running、主机在线、Agent 支持 lifecycle 时，
// 列表视图必须报告 hostOnline=true 且 lifecycle.supported=true。
//
// 历史 Bug：生产环境的 /api/aiagent/instances 对所有实例返回
// hostOnline=false / supported=false，但同一实例的 /status 与
// /api/aiagent/servers 都报告在线，导致面板与 App 显示「全部离线」。
func TestBuildInstanceViewReportsHostOnlineForManagedInstance(t *testing.T) {
	runtime := &lifecycleStubRuntime{
		online:   true,
		supports: true,
		status: LifecycleResult{
			Running:                true,
			PortListening:          true,
			ListenerMatchesProcess: true,
			PID:                    699301,
			ListenerPID:            699301,
		},
	}

	service := &Service{runtime: runtime}
	instance := Instance{
		ID:           "inst_1",
		ServerID:     "srv-1",
		Provider:     "opencode-v2",
		Port:         4096,
		Enabled:      true,
		DesiredState: DesiredStateRunning,
	}

	view := service.buildInstanceView(context.Background(), instance, true)

	if !view.HostOnline {
		t.Fatalf("hostOnline = false, want true (runtime online=%v supports=%v)", runtime.online, runtime.supports)
	}
	if !view.Lifecycle.Supported {
		t.Fatalf("lifecycle.supported = false, want true")
	}
	if !view.Lifecycle.Running {
		t.Fatalf("lifecycle.running = false, want true")
	}
	if !view.Status.HostOnline {
		t.Fatalf("status.hostOnline = false, want true")
	}
}

// 回归：主机离线时必须明确报告离线，不能因为 lifecycle 查询失败而静默当成「已停止」。
func TestBuildInstanceViewReportsOfflineHost(t *testing.T) {
	runtime := &lifecycleStubRuntime{
		online:   false,
		supports: false,
	}

	service := &Service{runtime: runtime}
	instance := Instance{
		ID:           "inst_3",
		ServerID:     "srv-offline",
		Provider:     "opencode-v2",
		Port:         4096,
		Enabled:      true,
		DesiredState: DesiredStateRunning,
	}

	view := service.buildInstanceView(context.Background(), instance, true)

	if view.HostOnline {
		t.Fatalf("hostOnline = true, want false when agent offline")
	}
	if view.Lifecycle.Supported {
		t.Fatalf("lifecycle.supported = true, want false when agent offline")
	}
}

// 回归：Agent 在线但不支持 lifecycle 能力时，hostOnline 仍应为 true
// （主机是在线的，只是不支持托管），避免 UI 把「不支持托管」误显示成「主机离线」。
func TestBuildInstanceViewHostOnlineWithoutLifecycleCapability(t *testing.T) {
	runtime := &lifecycleStubRuntime{
		online:   true,
		supports: false,
	}

	service := &Service{runtime: runtime}
	instance := Instance{
		ID:           "inst_4",
		ServerID:     "srv-1",
		Provider:     "opencode-v2",
		Port:         4096,
		Enabled:      true,
		DesiredState: DesiredStateRunning,
	}

	view := service.buildInstanceView(context.Background(), instance, true)

	if !view.HostOnline {
		t.Fatalf("hostOnline = false, want true: agent is online, only lifecycle capability is missing")
	}
	if view.Lifecycle.Supported {
		t.Fatalf("lifecycle.supported = true, want false")
	}
}

// 回归：Agent 实际在托管，但实例行的 desired_state 为空（存量实例）时，
// status 必须取自 Agent 上报的 lifecycle，而不是零值。
//
// 历史 Bug：视图按 desired_state 是否为空二选一，desired_state 为空的存量实例
// 走 probeInstance 但没有任何 Agent 侧托管信息，status.running 恒为 false，
// 与实测「端口在监听、健康检查正常」矛盾。
func TestBuildInstanceViewUsesLifecycleWhenAgentManagesLegacyInstance(t *testing.T) {
	runtime := &lifecycleStubRuntime{
		online:   true,
		supports: true,
		status: LifecycleResult{
			Managed:                true,
			Running:                true,
			DesiredRunning:         true,
			PortListening:          true,
			ListenerMatchesProcess: true,
			PID:                    699301,
			ListenerPID:            699301,
		},
	}

	service := &Service{runtime: runtime}
	instance := Instance{
		ID:       "inst_legacy",
		ServerID: "srv-1",
		Provider: "opencode-v2",
		Port:     4096,
		Enabled:  true,
		// DesiredState 为空：存量实例没有被回填期望状态。
	}

	view := service.buildInstanceView(context.Background(), instance, true)

	if !view.Lifecycle.Managed {
		t.Fatalf("lifecycle.managed = false, want true")
	}
	if !view.Status.ProcessRunning {
		t.Fatalf("status.processRunning = false, want true (agent reports running)")
	}
	if !view.Status.Online {
		t.Fatalf("status.online = false, want true (port listening + listener matches)")
	}
	if !view.HostOnline {
		t.Fatalf("hostOnline = false, want true")
	}
	if runtime.probeCalls != 0 {
		t.Fatalf("probe called %d times, want 0 for a managed instance", runtime.probeCalls)
	}
}

// 回归：未纳管且 Agent 未托管时仍走端口探测，使用探测结果。
func TestBuildInstanceViewFallsBackToProbeForUnmanagedInstance(t *testing.T) {
	runtime := &lifecycleStubRuntime{
		online:   true,
		supports: true,
		status:   LifecycleResult{Managed: false, Running: false},
		probe: ProbeResult{
			ProcessRunning:         true,
			PortListening:          true,
			ListenerMatchesProcess: true,
			PID:                    4242,
			ListenerPID:            4242,
		},
		// 探测在线后会做版本探测，这里显式返回“无此路径”，避免 nil 响应体。
		bodies: map[string]string{},
	}
	service := &Service{runtime: runtime}
	instance := Instance{
		ID:       "inst_manual",
		ServerID: "srv-1",
		Provider: "opencode",
		Port:     4096,
		Enabled:  true,
	}

	view := service.buildInstanceView(context.Background(), instance, true)

	if runtime.probeCalls != 1 {
		t.Fatalf("probe called %d times, want 1 for an unmanaged instance", runtime.probeCalls)
	}
	if !view.Status.Online || !view.Status.ProcessRunning {
		t.Fatalf("status = %+v, want online with process running", view.Status)
	}
	if !view.HostOnline {
		t.Fatalf("hostOnline = false, want true")
	}
}

// 回归：Agent 控制连接在线，但托管状态查询失败（老 Agent 不支持任务 / 超时）时，
// 必须回落到端口探测，不能采信零值 lifecycle 把运行中的实例显示成未运行。
func TestBuildInstanceViewFallsBackToProbeWhenLifecycleQueryFails(t *testing.T) {
	runtime := &stubRuntime{
		online: true, supportsLife: true,
		statusErr: errors.New("agent task unsupported"),
	}
	service := newTestService(t)
	service.SetAgentRuntime(runtime)

	instance := Instance{
		ID: "inst_1", ServerID: "s1", Provider: "opencode", Port: 4096,
		Enabled: true, DesiredState: DesiredStateRunning,
	}
	view := service.buildInstanceView(context.Background(), instance, true)

	if view.Lifecycle.Managed {
		t.Fatalf("lifecycle.managed = true, want false when status query failed")
	}
	// stubRuntime.Probe 返回零值（进程未运行），但账号访问必须落到探测路径本身：
	// 状态里有可区分的错误而不是被零值托管状态覆盖。
	if !view.HostOnline {
		t.Fatalf("hostOnline = false, want true (agent connection is online)")
	}
	if view.Status.Error == "" {
		t.Fatalf("expected a probe-derived status error, got empty")
	}
}

// 回归：托管实例同样要做版本探测，否则列表「版本」列恒为空。
func TestBuildInstanceViewDetectsVersionForManagedInstance(t *testing.T) {
	precomputed := LifecycleState{
		Managed: true, Running: true, Supported: true,
		PortListening: true, ListenerMatchesProcess: true, PID: 42, ListenerPID: 42,
	}
	runtime := &versionProbeRuntime{
		online: true,
		bodies: map[string]string{"/api/info": `{"version":"2.0.28"}`},
	}
	service := newTestService(t)
	service.SetAgentRuntime(runtime)

	instance := Instance{
		ID: "inst-1", ServerID: "srv-1", Provider: "opencode-v2", Port: 4096,
		Enabled: true, DesiredState: DesiredStateRunning,
	}
	view := service.buildInstanceViewWithHosts(context.Background(), instance, true, nil, &precomputed)

	if view.Status.DetectedVersion != "2.0.28" {
		t.Fatalf("detectedVersion = %q, want 2.0.28 for a managed instance", view.Status.DetectedVersion)
	}
	if !view.Status.Online {
		t.Fatal("version probe must not change the managed online verdict")
	}
}

type lifecycleStubRuntime struct {
	online   bool
	supports bool
	status   LifecycleResult
	probe    ProbeResult
	// probeCalls 记录 Probe 被调用次数，用于断言托管实例不再重复探测。
	probeCalls int
	// bodies 是版本探测的路径响应体；显式给出空 map，避免 nil 指针。
	bodies map[string]string
}

func (r *lifecycleStubRuntime) AgentOnline(string) bool { return r.online }

func (r *lifecycleStubRuntime) AgentSupportsAIAgentStream(string) bool { return r.supports }

func (r *lifecycleStubRuntime) AgentSupportsLifecycle(string) bool { return r.supports }

func (r *lifecycleStubRuntime) StartProcess(context.Context, string, LifecycleStartPayload) (LifecycleResult, error) {
	return r.status, nil
}

func (r *lifecycleStubRuntime) StopProcess(context.Context, string, string) (LifecycleResult, error) {
	return r.status, nil
}

func (r *lifecycleStubRuntime) ProcessStatus(context.Context, string, string) (LifecycleResult, error) {
	return r.status, nil
}

func (r *lifecycleStubRuntime) Probe(context.Context, string, string, int, []string) (ProbeResult, error) {
	r.probeCalls++
	return r.probe, nil
}

func (r *lifecycleStubRuntime) Diagnose(context.Context, string, string) (DiagnoseResult, error) {
	return DiagnoseResult{}, nil
}

func (r *lifecycleStubRuntime) RoundTrip(context.Context, string, int, AgentHTTPRequest) (AgentHTTPResponse, error) {
	// 探测在线后会做版本探测；返回 404 表示两端点都不存在，避免 nil 响应体。
	return AgentHTTPResponse{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func (r *lifecycleStubRuntime) OpenStream(context.Context, string, int) (io.ReadWriteCloser, error) {
	return nil, nil
}
