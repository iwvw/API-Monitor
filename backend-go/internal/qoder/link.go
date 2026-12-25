package qoder

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/modelwhitelist"
)

// linkedEndpointID 是插件接入模型网关端点列表时的固定端点 ID。
const linkedEndpointID = "qoder-internal"

// linkedEndpointName 是端点在模型网关端点列表里展示的名称。
const linkedEndpointName = "Qoder"

// handleLink 处理插件与模型网关端点的接入/断开/状态。
func (s *Service) handleLink(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.linkStatus(w, r)
	case http.MethodPost:
		s.linkCreate(w, r)
	case http.MethodDelete:
		s.linkDelete(w, r)
	default:
		responseJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "method not allowed"})
	}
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
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	defer db.Close()

	status := s.readLinkedEndpoint(ctx, db)
	if status == nil {
		responseJSON(w, map[string]interface{}{
			"linked":     false,
			"baseUrl":    s.linkBaseURL(),
			"endpointId": linkedEndpointID,
		})
		return
	}
	responseJSON(w, map[string]interface{}{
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
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	defer db.Close()

	if err := ensureModelHubEndpointsTable(ctx, db); err != nil {
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	// models 列保存上游完整目录；enabled_models 是唯一准入白名单；disabled_models 是兼容镜像。
	s.ensureModelWhitelist(ctx)
	allModels := s.allModelIDs()
	models := s.enabledModelIDs()
	modelsJSON, _ := json.Marshal(allModels)
	enabledJSON, _ := json.Marshal(models)
	disabled := modelwhitelist.Subtract(allModels, models)
	disabledJSON, _ := json.Marshal(disabled)
	now := time.Now().UTC().Format(time.RFC3339)

	_, err = db.ExecContext(ctx, `
		INSERT INTO modelhub_endpoints
			(id, name, base_url, api_key, headers, disabled_models, enabled_models, proxy_pool, proxy_batches,
			 auto_switch, proxy_enabled, force_proxy, rate_limit_retry_enabled,
			 rate_limit_retry_wait_seconds, protocol, status, enabled, models, model_names, created_at, last_checked, sort_order, plugin_id)
		VALUES (?, ?, ?, ?, '[]', ?, ?, '[]', '[]', 0, 0, 0, 1, 10, 'auto', 'unknown', 1, ?, '{}', ?, ?, 100, 'qoder')
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			base_url = excluded.base_url,
			api_key = excluded.api_key,
			models = excluded.models,
			disabled_models = excluded.disabled_models,
			enabled_models = excluded.enabled_models,
			model_names = excluded.model_names,
			enabled = 1,
			plugin_id = excluded.plugin_id`,
		linkedEndpointID, linkedEndpointName, s.linkBaseURL(), internalKey, string(disabledJSON), string(enabledJSON), string(modelsJSON), now, now)
	if err != nil {
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	responseJSON(w, map[string]interface{}{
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
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, `DELETE FROM modelhub_endpoints WHERE id = ?`, linkedEndpointID); err != nil {
		responseJSON(w, http.StatusInternalServerError, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	responseJSON(w, map[string]interface{}{"success": true, "linked": false})
}

// unlinkIfDisabled 供保存设置联动：插件被关闭时移除已接入的网关端点行。
func (s *Service) unlinkIfDisabled(ctx context.Context) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	_, _ = db.ExecContext(ctx, `DELETE FROM modelhub_endpoints WHERE id = ?`, linkedEndpointID)
}

// syncLinkedEndpointModels 把插件当前启用模型名单同步到已接入网关端点的
// models 列，并同时刷新 disabled_models。未接入时静默跳过。
//
// 为什么必须做：端点 models 列只在 linkCreate 时写过一次；若插件目录后来变化
// （例如模型表从 2 个扩到 14 个），历史行会停留在旧值，前端端点模型列表随之
// 显示过期内容。启动对账与保存设置时都应调用。
func (s *Service) syncLinkedEndpointModels(ctx context.Context) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	allModels := s.allModelIDs()
	models := s.enabledModelIDs()
	disabled := modelwhitelist.Subtract(allModels, models)
	disabledPayload, _ := json.Marshal(disabled)
	modelsPayload, _ := json.Marshal(allModels)
	enabledPayload, _ := json.Marshal(models)
	// 对外 id 就是官方模型名（人类可读），端点列表直接显示即可，无需 model_names
	// 补充映射；显式写空对象，清掉历史的「短 key → 官方名」旧映射。
	_, _ = db.ExecContext(ctx, `
		UPDATE modelhub_endpoints SET models = ?, disabled_models = ?, enabled_models = ?, model_names = '{}' WHERE id = ?`,
		string(modelsPayload), string(disabledPayload), string(enabledPayload), linkedEndpointID)
}

// allModelIDs 返回对外（带前缀）的完整模型目录 ID 列表。
func (s *Service) allModelIDs() []string {
	models := s.catalog()
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, s.prefixModel(m.ID))
	}
	return out
}

// ReconcileLinkedEndpoint 在启动时按当前启用名单对账已接入端点的 models 列。
// 只读静态目录快照，不回源；未接入时静默跳过。
func (s *Service) ReconcileLinkedEndpoint(ctx context.Context) {
	s.ensureModelWhitelist(ctx)
	s.syncLinkedEndpointModels(ctx)
}

// ensureModelHubEndpointsTable 幂等确保 modelhub_endpoints 表存在。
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
			model_names TEXT,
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
	if err != nil {
		return err
	}
	// 兼容旧库：CREATE TABLE IF NOT EXISTS 不会补新列。
	_, _ = db.ExecContext(ctx, `ALTER TABLE modelhub_endpoints ADD COLUMN enabled_models TEXT`)
	return nil
}
