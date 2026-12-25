package antigravity

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	engineag "github.com/iwvw/api-monitor/backend-go/internal/antigravity/engine/pkg/antigravity"
	"github.com/iwvw/api-monitor/backend-go/internal/applog"
	"github.com/iwvw/api-monitor/backend-go/internal/modelwhitelist"
	"github.com/iwvw/api-monitor/backend-go/internal/response"
)

func normalizeEnabledModels(names []string) []string {
	return modelwhitelist.Normalize(names)
}

func subtractModelNames(all, enabled []string) []string {
	return modelwhitelist.Subtract(all, enabled)
}

// enabledRawIDs 返回 rawNames 中处于启用白名单的上游模型 ID。
// EnabledModels 为 nil 时按旧黑名单语义计算（rawNames - DisabledModels）。
func enabledRawIDs(st Settings, rawNames []string) []string {
	out := make([]string, 0, len(rawNames))
	if st.EnabledModels != nil {
		enabled := make(map[string]bool, len(st.EnabledModels))
		for _, id := range normalizeEnabledModels(st.EnabledModels) {
			enabled[id] = true
		}
		for _, id := range rawNames {
			if enabled[id] {
				out = append(out, id)
			}
		}
		return out
	}
	disabled := make(map[string]bool, len(st.DisabledModels))
	for _, id := range st.DisabledModels {
		disabled[id] = true
	}
	for _, id := range rawNames {
		if !disabled[id] {
			out = append(out, id)
		}
	}
	return out
}

// effectiveEnabledFromCatalog 返回目录内启用的上游模型 ID 集合。
func effectiveEnabledFromCatalog(st Settings, models map[string]engineag.ModelInfo) map[string]bool {
	rawNames := make([]string, 0, len(models))
	for id := range models {
		rawNames = append(rawNames, id)
	}
	out := make(map[string]bool)
	for _, id := range enabledRawIDs(st, rawNames) {
		out[id] = true
	}
	return out
}

// initModelWhitelist 首次拿到目录后按「当前目录 - 旧停用名单」初始化白名单并持久化。
func (s *Service) initModelWhitelist(ctx context.Context, models map[string]engineag.ModelInfo) {
	st := s.Settings()
	if st.EnabledModels != nil || len(models) == 0 {
		return
	}
	rawNames := make([]string, 0, len(models))
	for id := range models {
		rawNames = append(rawNames, id)
	}
	sort.Strings(rawNames)
	st.EnabledModels = normalizeEnabledModels(enabledRawIDs(st, rawNames))
	_ = s.SaveSettings(ctx, st)
}

// ensureEndpointEnabledColumn 兼容测试/旧库中尚未包含 enabled_models 列的端点表。
// 列已存在或表不存在时的错误可安全忽略。
func (s *Service) ensureEndpointEnabledColumn(ctx context.Context, db *sql.DB) {
	_, _ = db.ExecContext(ctx, `ALTER TABLE modelhub_endpoints ADD COLUMN enabled_models TEXT`)
}

// pendingOAuth 暂存待完成授权的 PKCE verifier（按 state 索引，30 分钟过期）。
// 由服务端持有，前端只回传回调地址即可，避免 verifier 随前端状态丢失。
type pendingOAuthEntry struct {
	verifier  string
	createdAt time.Time
}

var (
	pendingOAuthMu sync.Mutex
	pendingOAuth   = map[string]pendingOAuthEntry{}
)

const pendingOAuthTTL = 30 * time.Minute

// linkedEndpointID 是插件接入模型网关端点列表时的固定端点 ID。
const linkedEndpointID = "antigravity-internal"

// linkedEndpointName 是端点在模型网关端点列表里展示的名称。
const linkedEndpointName = "Antigravity"

// internalKey 是网关转发时端点使用的占位 API Key：网关要求端点 api_key 非空，
// 但 antigravity 中继实际使用账号 token 鉴权，此 key 仅用于通过网关 key 选择。
const internalKey = "sk-antigravity-internal"

// ServeHTTP 是 Antigravity 插件的总入口：
//   - /v1/messages：Anthropic 兼容中继（需已授权并启用）
//   - /v1/chat/completions：OpenAI 兼容中继（网关转发走这条路）
//   - /api/antigravity/*：管理接口
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/v1/messages"):
		s.handleMessages(w, r)
	case strings.HasSuffix(path, "/v1/chat/completions"):
		s.handleOpenAIChat(w, r)
	case strings.HasSuffix(path, "/v1/models"):
		s.handleOpenAIModels(w, r)
	case path == "/api/antigravity/settings":
		s.handleSettings(w, r)
	case path == "/api/antigravity/status":
		s.handleStatus(w, r)
	case path == "/api/antigravity/accounts":
		s.handleAccounts(w, r)
	case path == "/api/antigravity/accounts/export":
		s.exportAccounts(w, r)
	case strings.HasPrefix(path, "/api/antigravity/accounts/"):
		s.handleAccountAction(w, r, strings.TrimPrefix(path, "/api/antigravity/accounts/"))
	case path == "/api/antigravity/oauth/auth-url":
		s.handleAuthURL(w, r)
	case path == "/api/antigravity/oauth/exchange":
		s.handleExchange(w, r)
	case path == "/api/antigravity/models":
		s.handleModels(w, r)
	case path == "/api/antigravity/models/toggle":
		s.handleToggleModel(w, r, "")
	case path == "/api/antigravity/models/toggle-batch":
		s.handleBatchToggleModels(w, r)
	case strings.HasPrefix(path, "/api/antigravity/models/toggle/"):
		s.handleToggleModel(w, r, strings.TrimPrefix(path, "/api/antigravity/models/toggle/"))
	case path == "/api/antigravity/link":
		s.handleLink(w, r)
	case path == "/api/antigravity/test":
		s.handleTest(w, r)
	case path == "/api/antigravity/quota":
		s.handleQuota(w, r)
	case path == "/api/antigravity/usage":
		s.handleUsage(w, r)
	default:
		response.Error(w, http.StatusNotFound, "antigravity route not found")
	}
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.Settings()
	enabled := 0
	for _, a := range st.Accounts {
		// 与选号判据保持一致：过期凭据不算可用，否则前端会显示「已授权」但实际不可转发。
		if accountAvailable(a) && strings.TrimSpace(a.ProjectID) != "" {
			enabled++
		}
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"enabled":      st.Enabled,
		"authorized":   enabled > 0,
		"accountCount": len(st.Accounts),
		"enabledCount": enabled,
		"proxyPoolId":  st.ProxyPoolID,
	})
}

func (s *Service) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "settings": s.publicSettings()})
	case http.MethodPut, http.MethodPost:
		var body Settings
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			response.Error(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		// 保留已有账号列表与模型白名单：设置表单不编辑账号，更不能把启停状态覆盖。
		cur := s.Settings()
		body.Accounts = cur.Accounts
		body.DisabledModels = cur.DisabledModels
		body.EnabledModels = cur.EnabledModels
		if err := s.SaveSettings(r.Context(), body); err != nil {
			response.Error(w, http.StatusInternalServerError, err.Error())
			return
		}
		// 关闭插件时同步移除已接入的网关端点行，避免端点仍暴露在列表。
		if !body.Enabled {
			s.unlinkIfDisabled(r.Context())
		}
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "settings": s.publicSettings()})
	default:
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// publicSettings 返回可下发前端的设置。账号不发凭据：账号列表由 /accounts 单独提供
// 脱敏视图，这里只回一个空数组占位，避免整对象 PUT 时把账号清空。
//
// DisabledModels 与 ModelAliases 必须原样回传：前端是整对象 PUT，服务端只回填 Accounts，
// 若这两个字段不下发，一次保存就会被零值覆盖。
func (s *Service) publicSettings() map[string]interface{} {
	st := s.Settings()
	return map[string]interface{}{
		"enabled":             st.Enabled,
		"proxyPoolId":         st.ProxyPoolID,
		"modelPrefix":         st.ModelPrefix,
		"quotaMonitorEnabled": st.QuotaMonitorEnabled,
		"disabledModels":      st.DisabledModels,
		"enabledModels":       st.EnabledModels,
		"modelAliases":        st.ModelAliases,
		"accountStrategy":     normalizeStrategy(st.AccountStrategy),
		"accounts":            []accountView{},
	}
}

// accountView 是返回给前端的账号展示结构（脱敏 token）。
type accountView struct {
	Name      string `json:"name"`
	Email     string `json:"email"`
	ProjectID string `json:"projectId"`
	PlanType  string `json:"planType"`
	TokenSet  bool   `json:"tokenSet"`
	Disabled  bool   `json:"disabled"`
	ExpiresAt int64  `json:"expiresAt"`
	CallCount int64  `json:"callCount"`
	// TokenState 是凭据状态：valid / expiring / expired / unknown。
	TokenState string `json:"tokenState"`
	// ExpiresInSeconds 是距过期的剩余秒数，仅在尚未过期时下发。
	ExpiresInSeconds int64 `json:"expiresInSeconds,omitempty"`
	// Available 是综合判据（未停用 + 有凭据 + 未过期），前端状态列用它而非 Disabled。
	Available bool `json:"available"`
	// LastError 是最近一次刷新/调用失败原因，供排障。
	LastError string `json:"lastError,omitempty"`
}

// handleAccounts 列出账号或导入授权文件。
func (s *Service) handleAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		st := s.Settings()
		out := make([]accountView, 0, len(st.Accounts))
		for _, a := range st.Accounts {
			view := accountView{
				Name:       a.Name,
				Email:      a.Email,
				ProjectID:  a.ProjectID,
				PlanType:   a.PlanType,
				TokenSet:   strings.TrimSpace(a.AccessToken) != "",
				Disabled:   a.Disabled,
				ExpiresAt:  a.ExpiresAt,
				CallCount:  s.callCount(a.Email),
				TokenState: tokenState(a),
				Available:  accountAvailable(a),
				LastError:  a.LastError,
			}
			if a.ExpiresAt > 0 {
				if left := a.ExpiresAt - time.Now().Unix(); left > 0 {
					view.ExpiresInSeconds = left
				}
			}
			out = append(out, view)
		}
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "accounts": out})
	case http.MethodPost:
		s.importAccounts(w, r)
	default:
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleAccountAction 处理单账号动作：DELETE 删除，POST .../toggle 启停，PUT 编辑。
func (s *Service) handleAccountAction(w http.ResponseWriter, r *http.Request, action string) {
	action = strings.TrimSuffix(action, "/")
	switch {
	case r.Method == http.MethodDelete:
		s.deleteAccount(w, r, action)
	case r.Method == http.MethodPost && strings.HasSuffix(action, "/toggle"):
		s.toggleAccount(w, r, strings.TrimSuffix(action, "/toggle"))
	case r.Method == http.MethodPut:
		s.updateAccount(w, r, action)
	default:
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// updateAccount 编辑账号可编辑字段（显示名、套餐）。
func (s *Service) updateAccount(w http.ResponseWriter, r *http.Request, email string) {
	var body struct {
		Name     string `json:"name"`
		PlanType string `json:"planType"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		response.Error(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	st := s.Settings()
	for i := range st.Accounts {
		if strings.EqualFold(st.Accounts[i].Email, email) {
			st.Accounts[i].Name = strings.TrimSpace(body.Name)
			if body.PlanType != "" {
				st.Accounts[i].PlanType = strings.TrimSpace(body.PlanType)
			}
			if err := s.SaveSettings(r.Context(), st); err != nil {
				response.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
			response.JSON(w, http.StatusOK, map[string]interface{}{"success": true})
			return
		}
	}
	response.Error(w, http.StatusNotFound, "账号不存在")
}

func (s *Service) deleteAccount(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	st := s.Settings()
	out := st.Accounts[:0]
	for _, a := range st.Accounts {
		if !strings.EqualFold(a.Email, email) {
			out = append(out, a)
		}
	}
	if len(out) == len(st.Accounts) {
		response.Error(w, http.StatusNotFound, "账号不存在")
		return
	}
	st.Accounts = out
	if err := s.SaveSettings(ctx, st); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (s *Service) toggleAccount(w http.ResponseWriter, r *http.Request, email string) {
	var body struct {
		Disabled *bool `json:"disabled"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Disabled == nil {
		response.Error(w, http.StatusBadRequest, "缺少 disabled")
		return
	}
	st := s.Settings()
	for i := range st.Accounts {
		if strings.EqualFold(st.Accounts[i].Email, email) {
			st.Accounts[i].Disabled = *body.Disabled
			if err := s.SaveSettings(r.Context(), st); err != nil {
				response.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
			response.JSON(w, http.StatusOK, map[string]interface{}{"success": true})
			return
		}
	}
	response.Error(w, http.StatusNotFound, "账号不存在")
}

// importAccounts 导入授权文件（账号凭证数组 JSON）。
func (s *Service) importAccounts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Accounts []Account `json:"accounts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		response.Error(w, http.StatusBadRequest, "请求体解析失败")
		return
	}
	if len(body.Accounts) == 0 {
		response.Error(w, http.StatusBadRequest, "没有可导入的账号")
		return
	}
	st := s.Settings()
	seen := map[string]bool{}
	for _, a := range st.Accounts {
		seen[strings.ToLower(a.Email)] = true
	}
	added := 0
	for _, a := range body.Accounts {
		if strings.TrimSpace(a.Email) == "" || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if seen[strings.ToLower(a.Email)] {
			continue
		}
		seen[strings.ToLower(a.Email)] = true
		st.Accounts = append(st.Accounts, a)
		added++
	}
	if err := s.SaveSettings(r.Context(), st); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "added": added})
}

// exportAccounts 导出授权文件（账号凭证 JSON，含 token）。
func (s *Service) exportAccounts(w http.ResponseWriter, r *http.Request) {
	st := s.Settings()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=antigravity-accounts-%s.json", time.Now().Format("20060102")))
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"accounts": st.Accounts})
}

// handleAuthURL 生成 OAuth 授权 URL，verifier 暂存服务端（按 state）。
func (s *Service) handleAuthURL(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	state, err := engineag.GenerateState()
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	verifier, err := engineag.GenerateCodeVerifier()
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	challenge := engineag.GenerateCodeChallenge(verifier)
	authURL := engineag.BuildAuthorizationURL(state, challenge)

	now := time.Now()
	pendingOAuthMu.Lock()
	for st, e := range pendingOAuth {
		if now.Sub(e.createdAt) > pendingOAuthTTL {
			delete(pendingOAuth, st)
		}
	}
	pendingOAuth[state] = pendingOAuthEntry{verifier: verifier, createdAt: now}
	pendingOAuthMu.Unlock()

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"authUrl": authURL,
		"state":   state,
		// verifier 一并返回给前端持有：服务重启/多实例/TTL 过期时
		// exchange 仍可用请求体里的 verifier 完成授权，不依赖服务端内存。
		"verifier": verifier,
	})
}

// handleExchange 用授权回调地址换取 token，追加为账号。
func (s *Service) handleExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Code        string `json:"code"`
		State       string `json:"state"`
		Verifier    string `json:"verifier"`
		CallbackURL string `json:"callbackUrl"`
		Name        string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		response.Error(w, http.StatusBadRequest, "请求体解析失败")
		return
	}

	if strings.TrimSpace(body.CallbackURL) != "" {
		u, err := url.Parse(strings.TrimSpace(body.CallbackURL))
		if err != nil {
			response.Error(w, http.StatusBadRequest, "回调地址解析失败")
			return
		}
		body.Code = u.Query().Get("code")
		body.State = u.Query().Get("state")
	}

	body.Code = strings.TrimSpace(body.Code)
	body.State = strings.TrimSpace(body.State)
	if body.Code == "" {
		response.Error(w, http.StatusBadRequest, "缺少授权 code，请粘贴完整回调地址")
		return
	}

	verifier := strings.TrimSpace(body.Verifier)
	if state := body.State; state != "" {
		pendingOAuthMu.Lock()
		if e, ok := pendingOAuth[state]; ok {
			verifier = e.verifier
			delete(pendingOAuth, state)
		}
		pendingOAuthMu.Unlock()
	}
	if verifier == "" {
		response.Error(w, http.StatusBadRequest, "缺少 code verifier，请重新发起授权")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	client, err := engineag.NewClient("")
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	tok, err := client.ExchangeCode(ctx, body.Code, verifier)
	if err != nil {
		response.Error(w, http.StatusBadGateway, "token 交换失败: "+err.Error())
		return
	}

	user, err := client.GetUserInfo(ctx, tok.AccessToken)
	if err != nil {
		response.Error(w, http.StatusBadGateway, "获取用户信息失败: "+err.Error())
		return
	}

	projResp, _, err := client.LoadCodeAssist(ctx, tok.AccessToken)
	if err != nil {
		response.Error(w, http.StatusBadGateway, "加载 Code Assist 失败: "+err.Error())
		return
	}
	projectID := projResp.CloudAICompanionProject
	tierID := projResp.GetTier()
	planType := engineag.TierIDToPlanType(tierID)

	expiresAt := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	st := s.Settings()
	for i := range st.Accounts {
		if strings.EqualFold(st.Accounts[i].Email, user.Email) {
			// 覆盖已有账号。
			st.Accounts[i].AccessToken = tok.AccessToken
			st.Accounts[i].RefreshToken = tok.RefreshToken
			st.Accounts[i].ExpiresAt = expiresAt
			st.Accounts[i].ProjectID = projectID
			st.Accounts[i].PlanType = planType
			if body.Name != "" {
				st.Accounts[i].Name = body.Name
			}
			st.Accounts[i].Disabled = false
			if err := s.SaveSettings(ctx, st); err != nil {
				response.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
			response.JSON(w, http.StatusOK, map[string]interface{}{
				"success": true, "email": user.Email, "projectId": projectID, "planType": planType, "updated": true,
			})
			return
		}
	}
	st.Accounts = append(st.Accounts, Account{
		Name:         body.Name,
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    expiresAt,
		Email:        user.Email,
		ProjectID:    projectID,
		PlanType:     planType,
	})
	if err := s.SaveSettings(ctx, st); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success": true, "email": user.Email, "projectId": projectID, "planType": planType, "updated": false,
	})
}

// handleOpenAIChat OpenAI 兼容 chat.completions 入口（网关转发路径）。
func (s *Service) handleOpenAIChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st := s.Settings()
	if !st.Enabled {
		oaiCompatError(w, http.StatusNotFound, "invalid_request_error", "Antigravity 插件未启用")
		return
	}
	if !s.hasAuthorizedAccounts() {
		oaiCompatError(w, http.StatusBadGateway, "authentication_error", "尚无可用账号，请先完成 Google 账号授权")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		oaiCompatError(w, http.StatusBadRequest, "invalid_request_error", "读取请求体失败")
		return
	}
	var oaiReq openAIChatRequest
	if err := json.Unmarshal(body, &oaiReq); err != nil {
		oaiCompatError(w, http.StatusBadRequest, "invalid_request_error", "请求体解析失败")
		return
	}
	if strings.TrimSpace(oaiReq.Model) == "" {
		oaiCompatError(w, http.StatusBadRequest, "invalid_request_error", "缺少 model")
		return
	}
	if len(oaiReq.Messages) == 0 {
		oaiCompatError(w, http.StatusBadRequest, "invalid_request_error", "缺少 messages")
		return
	}
	if err := s.forwardOpenAIChat(r.Context(), w, &oaiReq); err != nil {
		oaiCompatError(w, http.StatusBadGateway, "upstream_error", err.Error())
	}
}

// oaiCompatError 输出 OpenAI 兼容错误。
func oaiCompatError(w http.ResponseWriter, status int, errType, msg string) {
	response.JSON(w, status, map[string]interface{}{
		"error": map[string]interface{}{"message": msg, "type": errType, "code": status},
	})
}

// handleMessages Anthropic Messages 兼容端点。
func (s *Service) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st := s.Settings()
	if !st.Enabled {
		claudeError(w, http.StatusNotFound, "invalid_request_error", "Antigravity 插件未启用")
		return
	}
	if !s.hasAuthorizedAccounts() {
		claudeError(w, http.StatusBadGateway, "authentication_error", "尚无可用账号，请先完成 Google 账号授权")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		claudeError(w, http.StatusBadRequest, "invalid_request_error", "读取请求体失败")
		return
	}
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	if err := s.ForwardClaude(r.Context(), w, body, probe.Stream); err != nil {
		claudeError(w, http.StatusBadGateway, "api_error", err.Error())
	}
}

// handleModels 拉取模型列表。
//
// 传 `?email=` 时只拉该账号（用于「这个账号能用哪些模型」的排障视图）；
// 不传时取**所有可用账号的并集** —— 与端点列表的口径保持一致，否则会出现
// 「某个模型能用但面板里看不到」或反之的不一致。
func (s *Service) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	email := r.URL.Query().Get("email")
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	var models map[string]engineag.ModelInfo
	if strings.TrimSpace(email) != "" {
		// 指定账号：保持原有单账号视图。
		m, err := s.FetchModels(ctx, email)
		if err != nil {
			response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		models = m
	} else {
		// 全部账号取并集；一个账号都拉不到才算失败。
		models = s.fetchExposedModels(ctx)
		if len(models) == 0 {
			response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": "没有可用账号或全部账号拉取失败"})
			return
		}
	}
	if strings.TrimSpace(email) == "" {
		// 全部账号取并集时 fetchExposedModels 已触发首次白名单初始化。
		s.initModelWhitelist(ctx, models)
	}
	enabled := effectiveEnabledFromCatalog(s.Settings(), models)
	names := make([]string, 0, len(models))
	for k := range models {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]map[string]interface{}, 0, len(names))
	for _, n := range names {
		mi := models[n]
		// 静态目录登记过的公开模型用本地展示名（上游 displayName 对存量模型不可靠）；
		// 未登记的新模型回退上游返回值。
		displayName := mi.DisplayName
		if static := engineag.StaticDisplayName(n); static != "" {
			displayName = static
		}
		thinkingMeta := engineag.DescribeModelThinking(n, mi, s.variantLevelsFor(n))
		supportsThinking := mi.SupportsThinking
		if thinkingMeta != nil && thinkingMeta.Supported && supportsThinking == nil {
			yes := true
			supportsThinking = &yes
		}
		item := map[string]interface{}{
			"id":               n,
			"alias":            s.aliasForUpstream(n),
			"displayName":      displayName,
			"maxTokens":        mi.MaxTokens,
			"maxOutputTokens":  mi.MaxOutputTokens,
			"supportsThinking": supportsThinking,
			"enabled":          enabled[n],
		}
		if thinkingMeta != nil {
			item["thinking"] = thinkingMeta
		}
		out = append(out, item)
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "models": out})
}

// handleToggleModel 切换单个模型的启用/停用。
func (s *Service) handleToggleModel(w http.ResponseWriter, r *http.Request, modelID string) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		response.Error(w, http.StatusBadRequest, "缺少 enabled")
		return
	}
	// 首次切换前若白名单尚未初始化，先拉一次目录完成迁移（失败时保持旧黑名单语义）。
	s.initModelWhitelist(r.Context(), s.fetchExposedModels(r.Context()))
	if err := s.toggleEnabledModels(r.Context(), []string{modelID}, *body.Enabled); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// handleBatchToggleModels 批量启用/停用模型。
func (s *Service) handleBatchToggleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Enabled *bool    `json:"enabled"`
		Models  []string `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		response.Error(w, http.StatusBadRequest, "缺少 enabled")
		return
	}
	s.initModelWhitelist(r.Context(), s.fetchExposedModels(r.Context()))
	if err := s.toggleEnabledModels(r.Context(), body.Models, *body.Enabled); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// toggleEnabledModels 把给定上游模型 ID 批量写入/移出白名单（同时维护旧黑名单镜像）。
func (s *Service) toggleEnabledModels(ctx context.Context, ids []string, enabled bool) error {
	st := s.Settings()
	disabled := map[string]bool{}
	for _, d := range st.DisabledModels {
		disabled[d] = true
	}
	if st.EnabledModels != nil {
		enabledSet := map[string]bool{}
		for _, id := range st.EnabledModels {
			enabledSet[id] = true
		}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if enabled {
				enabledSet[id] = true
				delete(disabled, id)
			} else {
				delete(enabledSet, id)
				disabled[id] = true
			}
		}
		next := make([]string, 0, len(enabledSet))
		for id := range enabledSet {
			next = append(next, id)
		}
		st.EnabledModels = normalizeEnabledModels(next)
	} else {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if enabled {
				delete(disabled, id)
			} else {
				disabled[id] = true
			}
		}
	}
	st.DisabledModels = st.DisabledModels[:0]
	for id := range disabled {
		st.DisabledModels = append(st.DisabledModels, id)
	}
	sort.Strings(st.DisabledModels)
	return s.SaveSettings(ctx, st)
}

// handleTest 测试上游连通性。
func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if !s.hasAuthorizedAccounts() {
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": "尚无可用账号"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	acc := s.findAccount(body.Email)
	if acc == nil {
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": "账号不存在"})
		return
	}
	client, err := engineag.NewClient("")
	if err != nil {
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	_, err = client.FetchUserInfo(ctx, acc.AccessToken, acc.ProjectID)
	if err != nil {
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// handleQuota 拉取账号的配额摘要（credits 余额 + bucket 窗口）。
func (s *Service) handleQuota(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	email := r.URL.Query().Get("email")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	view, err := s.FetchQuota(ctx, email)
	if err != nil {
		response.JSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "quota": view})
}
func (s *Service) handleLink(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.linkStatus(w, r)
	case http.MethodPost:
		s.linkCreate(w, r)
	case http.MethodDelete:
		s.linkDelete(w, r)
	default:
		response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// linkBaseURL 构造 loopback 基址。
func (s *Service) linkBaseURL() string {
	port := s.cfg.Port
	if port <= 0 {
		port = 3000
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/api/antigravity/v1"
}

type linkedEndpointInfo struct {
	id      string
	name    string
	baseURL string
	enabled int
	models  []string
}

func (s *Service) readLinkedEndpoint(ctx context.Context, db *sql.DB) *linkedEndpointInfo {
	var id, name, baseURL string
	var enabled int
	var modelsRaw sql.NullString
	err := db.QueryRowContext(ctx, `
		SELECT id, name, base_url, enabled, COALESCE(models,'')
		FROM modelhub_endpoints WHERE id = ?`, linkedEndpointID).Scan(&id, &name, &baseURL, &enabled, &modelsRaw)
	if err != nil {
		return nil
	}
	info := &linkedEndpointInfo{id: id, name: name, baseURL: baseURL, enabled: enabled}
	if modelsRaw.Valid && modelsRaw.String != "" {
		_ = json.Unmarshal([]byte(modelsRaw.String), &info.models)
	}
	return info
}

func (s *Service) linkStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer db.Close()

	status := s.readLinkedEndpoint(ctx, db)
	if status == nil {
		response.JSON(w, http.StatusOK, map[string]interface{}{
			"linked":     false,
			"baseUrl":    s.linkBaseURL(),
			"endpointId": linkedEndpointID,
		})
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"linked":     status.enabled == 1,
		"baseUrl":    status.baseURL,
		"endpointId": status.id,
		"name":       status.name,
		"models":     status.models,
	})
}

func (s *Service) linkCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer db.Close()

	if err := ensureModelHubEndpointsTable(ctx, db); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	rawNames := s.fetchModelNames(ctx)
	allModels := s.prefixModelNames(rawNames)
	st := s.Settings()
	enabledModels := s.prefixModelNames(enabledRawIDs(st, rawNames))
	disabledModels := subtractModelNames(allModels, enabledModels)
	modelsJSON, _ := json.Marshal(allModels)
	enabledJSON, _ := json.Marshal(enabledModels)
	disabledJSON, _ := json.Marshal(disabledModels)
	now := time.Now().UTC().Format(time.RFC3339)

	_, err = db.ExecContext(ctx, `
		INSERT INTO modelhub_endpoints
			(id, name, base_url, api_key, headers, disabled_models, enabled_models, proxy_pool, proxy_batches,
			 auto_switch, proxy_enabled, force_proxy, rate_limit_retry_enabled,
			 rate_limit_retry_wait_seconds, protocol, status, enabled, models, created_at, last_checked, sort_order, plugin_id)
		VALUES (?, ?, ?, ?, '[]', ?, ?, '[]', '[]', 0, 0, 0, 1, 10, 'auto', 'unknown', 1, ?, ?, ?, 100, 'antigravity')
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			base_url = excluded.base_url,
			api_key = excluded.api_key,
			models = excluded.models,
			disabled_models = excluded.disabled_models,
			enabled_models = excluded.enabled_models,
			enabled = 1,
			plugin_id = excluded.plugin_id`,
		linkedEndpointID, linkedEndpointName, s.linkBaseURL(), internalKey, string(disabledJSON), string(enabledJSON), string(modelsJSON), now, now)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success":    true,
		"linked":     true,
		"endpointId": linkedEndpointID,
		"baseUrl":    s.linkBaseURL(),
		"models":     allModels,
	})
}

func (s *Service) linkDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	db, err := s.open(ctx)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, `DELETE FROM modelhub_endpoints WHERE id = ?`, linkedEndpointID); err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{"success": true, "linked": false})
}

// unlinkIfDisabled 供保存设置联动：插件被关闭（enabled=false）时移除
// 已接入的网关端点行，避免端点仍暴露在列表。失败静默，不影响保存结果。
func (s *Service) unlinkIfDisabled(ctx context.Context) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	_, _ = db.ExecContext(ctx, `DELETE FROM modelhub_endpoints WHERE id = ?`, linkedEndpointID)
}

// fetchModelNames 尝试从上游拉取模型名列表；失败时用内置默认模型名。
func (s *Service) fetchModelNames(ctx context.Context) []string {
	names := s.fetchModelNamesNoFallback(ctx)
	if len(names) > 0 {
		return names
	}
	return defaultModelNames()
}

// fetchModelNamesNoFallback 从上游拉取模型名列表；失败时返回空切片（不写兜底），
// 让调用方（如前缀变更刷新）据此保留库中已有模型，而不是覆盖成硬编码默认列表。
//
// **多账号取并集**：不同账号的模型权限不同（有的账号有 gemini-4-argon，有的没有），
// 只按单个账号拉会让别的账号独有的模型永远进不了端点列表 —— 表现就是
// 「某个模型明明能用，端点列表里却看不到」。因此这里遍历所有可用账号取并集。
// 全部账号都失败时返回空切片，调用方据此保留库中已有名单。
func (s *Service) fetchModelNamesNoFallback(ctx context.Context) []string {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return s.fetchModelNamesUnion(ctx)
}

// fetchExposedModels 拉取全部账号模型并集 → 刷新「基础名→档位」缓存 → 折叠思考档位变体，
// 得到对外暴露的模型表。所有对外列表（/v1/models、/models、端点刷新）都走它，
// 保证「列表里看到的名字」与「请求时能解析回上游变体的名字」一致。
func (s *Service) fetchExposedModels(ctx context.Context) map[string]engineag.ModelInfo {
	union := s.fetchModelsUnion(ctx)
	if len(union) == 0 {
		return union
	}
	s.setModelVariants(engineag.ThinkingVariantLevels(union))
	exposed := engineag.CollapseThinkingVariants(union)
	s.initModelWhitelist(ctx, exposed)
	return exposed
}

// fetchModelNamesUnion 遍历所有可用账号拉模型目录并取并集，折叠思考档位变体后返回名字。
//
// 单个账号失败只跳过它（不影响其它账号）；至少一个账号成功即视为本轮成功。
func (s *Service) fetchModelNamesUnion(ctx context.Context) []string {
	models := s.fetchExposedModels(ctx)
	out := make([]string, 0, len(models))
	for id := range models {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// fetchModelsUnion 遍历所有可用账号拉模型目录并取并集（带元数据）。
//
// 一次遍历同时拿到 id 与 displayName 等元数据，**不要**再单独为元数据遍历一遍
// 账号：那会让上游请求数翻倍（2N），而 Antigravity 的上游对目录请求有频率限制。
//
// 单个账号失败只跳过它；全部失败返回空 map，调用方据此保留库中已有名单。
func (s *Service) fetchModelsUnion(ctx context.Context) map[string]engineag.ModelInfo {
	accounts := s.Settings().Accounts
	union := make(map[string]engineag.ModelInfo, 64)
	succeeded := 0
	for i := range accounts {
		acc := accounts[i]
		// 用 accountAvailableForRelay：FetchModels 必须带 ProjectID，
		// 缺它的账号必然失败，提前跳过可避免每轮刷 warn 噪音。
		if !accountAvailableForRelay(acc) {
			continue
		}
		models, err := s.FetchModels(ctx, acc.Email)
		if err != nil {
			applog.Warn(nil, "antigravity", "拉取模型目录失败", "email", acc.Email, "error", err.Error())
			continue
		}
		succeeded++
		for id, info := range models {
			// 同一模型在不同账号下元数据可能略有差异，保留首次出现的。
			if _, ok := union[id]; !ok {
				union[id] = info
			}
		}
	}
	if succeeded == 0 {
		return map[string]engineag.ModelInfo{}
	}
	return union
}

// defaultModelNames 上游不可达时的兜底模型列表。
func defaultModelNames() []string {
	return []string{
		"claude-sonnet-4-6",
		"claude-sonnet-4-6-20250805",
		"claude-opus-4-6",
		"claude-opus-4-6-thinking",
		"claude-3-5-haiku",
		"gemini-2.5-pro",
		"gemini-2.5-flash",
		"gemini-2.5-flash-lite",
	}
}

// ensureModelHubEndpointsTable 幂等确保 modelhub_endpoints 表存在（列定义与 modelhub 模块一致）。
func ensureModelHubEndpointsTable(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS modelhub_endpoints (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			base_url TEXT NOT NULL,
			api_key TEXT NOT NULL,
			headers TEXT,
			disabled_models TEXT,
			enabled_models TEXT,
			proxy_pool TEXT,
			proxy_batches TEXT,
			auto_switch INTEGER DEFAULT 0,
			proxy_enabled INTEGER DEFAULT 0,
			force_proxy INTEGER DEFAULT 0,
			rate_limit_retry_enabled INTEGER DEFAULT 1,
			rate_limit_retry_wait_seconds INTEGER DEFAULT 10,
			status TEXT DEFAULT 'unknown',
			enabled INTEGER DEFAULT 1,
			models TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_used DATETIME,
			last_checked DATETIME,
			sort_order INTEGER DEFAULT 0,
			priority INTEGER DEFAULT 0,
			weight INTEGER DEFAULT 100,
			models_url TEXT,
			pricing TEXT,
			proxy_pool_id TEXT,
			plugin_id TEXT
		)`)
	return err
}

// claudeError 输出 Anthropic 兼容错误格式。
func claudeError(w http.ResponseWriter, status int, errType, msg string) {
	response.JSON(w, status, map[string]interface{}{
		"type": "error",
		"error": map[string]interface{}{
			"type":    errType,
			"message": msg,
		},
	})
}
