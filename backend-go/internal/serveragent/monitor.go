package serveragent

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/applog"
	"github.com/iwvw/api-monitor/backend-go/internal/response"
	"github.com/iwvw/api-monitor/backend-go/internal/timeutil"
)

func (s *Service) handleMonitor(w http.ResponseWriter, r *http.Request, db *sql.DB, subparts []string) {
	if len(subparts) == 1 && subparts[0] == "status" && r.Method == http.MethodGet {
		s.getMonitorStatus(w, r, db)
		return
	}

	if len(subparts) == 1 && subparts[0] == "collect" && r.Method == http.MethodPost {
		s.collectMonitorMetrics(w, r, db)
		return
	}

	if len(subparts) == 1 && subparts[0] == "config" {
		if r.Method == http.MethodGet {
			s.getMonitorConfig(w, r, db)
		} else if r.Method == http.MethodPut {
			s.updateMonitorConfig(w, r, db)
		} else {
			response.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	if len(subparts) == 1 && subparts[0] == "logs" && r.Method == http.MethodGet {
		s.listMonitorLogs(w, r, db)
		return
	}

	response.Error(w, http.StatusNotFound, "monitor sub-route not found")
}

func (s *Service) getMonitorStatus(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	var interval int
	var autoStart int
	err := db.QueryRowContext(r.Context(), "SELECT COALESCE(metrics_collect_interval, 300), auto_start FROM server_monitor_config WHERE id = 1").Scan(&interval, &autoStart)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.lastCollectMu.RLock()
	var lastCollectVal interface{} = nil
	if !s.lastCollect.IsZero() {
		lastCollectVal = s.lastCollect.Format("2006-01-02 15:04:05")
	}
	s.lastCollectMu.RUnlock()

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"status": map[string]interface{}{
			"running":     autoStart == 1,
			"isRunning":   autoStart == 1,
			"interval":    interval * 1000,
			"collector":   "go",
			"lastCollect": lastCollectVal,
		},
	})
}

// counterWrapped 判断某个方向的网卡累计计数器是否发生了回绕。
//
// 主机重启后 /proc/net/dev 从 0 重新计数，新一轮的原始值会小于上一轮记录值。
// 必须同时满足 lastRaw > 0 且 raw > 0：raw == 0 往往意味着 cached_info 尚未
// 落库（容器刚重启、本轮还没采集），把这种「无数据」当成回绕会把进位凭空放大。
func counterWrapped(lastRaw, raw int64) bool {
	return lastRaw > 0 && raw > 0 && raw < lastRaw
}

// syncTrafficCycleBaselines 维护主机流量周期的基线，并处理网卡计数器跨重启回绕。
//
// 两个职责：
//  1. 周期回滚：越过周期边界时把基线推进到当前「有效累计」，使「本期用量 =
//     有效累计 - 基线」自动归零（calendar_month / monthly 自动推导）。
//  2. 跨重启进位：主机重启后网卡累计计数器（/proc/net/dev）从 0 重新计数。
//     一旦观测到原始计数器回绕，就把上一代计数器的总量并入 carry，
//     有效累计 = carry + 原始计数器 保持单调递增，本期用量不再归零。
//
// 基线一律以「有效累计」为口径。carry 只增不减，因此回绕时基线无需改动。
func (s *Service) syncTrafficCycleBaselines(ctx context.Context, db *sql.DB) {
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(traffic_cycle_type,'none'), COALESCE(traffic_cycle_day,1), COALESCE(traffic_limit_mode,'total'), COALESCE(traffic_cycle_start,''), COALESCE(traffic_cycle_end,''), COALESCE(traffic_cycle_baseline,0), COALESCE(traffic_cycle_baseline_rx,0), COALESCE(traffic_cycle_baseline_tx,0), COALESCE(traffic_carry_rx,0), COALESCE(traffic_carry_tx,0), COALESCE(traffic_last_raw_rx,0), COALESCE(traffic_last_raw_tx,0), COALESCE(cached_info,'{}') FROM server_accounts`)
	if err != nil {
		return
	}
	type candidate struct {
		id, cycleType, limitMode, cycleStart, cycleEnd, cached string
		cycleDay                                               int
		baseline, baselineRx, baselineTx                       int64
		carryRx, carryTx, lastRawRx, lastRawTx                 int64
	}
	var list []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.cycleType, &c.cycleDay, &c.limitMode, &c.cycleStart, &c.cycleEnd, &c.baseline, &c.baselineRx, &c.baselineTx, &c.carryRx, &c.carryTx, &c.lastRawRx, &c.lastRawTx, &c.cached); err == nil {
			list = append(list, c)
		}
	}
	rows.Close()

	loc := timeutil.LocationFromSettings(ctx, db)
	now := time.Now()

	for _, c := range list {
		cycleType := normalizeTrafficCycleType(c.cycleType)
		windowType := cycleType
		if windowType == "none" {
			windowType = "calendar_month"
		}
		var metrics map[string]interface{}
		if err := json.Unmarshal([]byte(c.cached), &metrics); err != nil || len(metrics) == 0 {
			continue
		}
		rawRx, rawTx := trafficTotalsFromMetrics(metrics)

		// 回绕判定必须同时满足 lastRaw > 0 且 raw > 0：raw == 0 往往意味着
		// cached_info 尚未落库（容器刚重启、本轮还没采集），把这种「无数据」
		// 当成回绕会把进位凭空放大。只增不减，正常增长不会触碰 carry。
		carryRx, carryTx := c.carryRx, c.carryTx
		if counterWrapped(c.lastRawRx, rawRx) {
			carryRx += c.lastRawRx
			applog.Warn(ctx, "serveragent", "网卡 rx 计数器回绕，已并入跨重启累计进位",
				"server_id", c.id, "prev_raw_rx", c.lastRawRx, "now_raw_rx", rawRx, "carry_rx", carryRx)
		}
		if counterWrapped(c.lastRawTx, rawTx) {
			carryTx += c.lastRawTx
			applog.Warn(ctx, "serveragent", "网卡 tx 计数器回绕，已并入跨重启累计进位",
				"server_id", c.id, "prev_raw_tx", c.lastRawTx, "now_raw_tx", rawTx, "carry_tx", carryTx)
		}
		effRx, effTx := rawRx+carryRx, rawTx+carryTx

		// raw == 0 通常是本轮未采集（cached_info 缺 network 字段），不是计数器真的
		// 归零：保留上一轮的非零观测值，否则下一轮恢复上报后就再也识别不出真正的
		// 回绕（last_raw 已被 0 覆盖），跨重启进位会丢失。
		nextRawRx, nextRawTx := rawRx, rawTx
		if nextRawRx == 0 && c.lastRawRx > 0 {
			nextRawRx = c.lastRawRx
		}
		if nextRawTx == 0 && c.lastRawTx > 0 {
			nextRawTx = c.lastRawTx
		}

		nowStr := time.Now().UTC().Format(time.RFC3339)
		counterChanged := carryRx != c.carryRx || carryTx != c.carryTx || nextRawRx != c.lastRawRx || nextRawTx != c.lastRawTx

		setBaselineRx := false
		setBaseline := false
		setWindow := false
		var newBaseline int64
		startStr, endStr := "", ""

		// custom 周期由用户手动维护窗口，无法自动推导；仅在分方向基线缺失时
		// 一次性初始化，使「本期」从配置时刻开始累计。
		if cycleType == "custom" {
			if c.baselineRx <= 0 || c.baselineTx <= 0 {
				setBaselineRx = true
			}
		} else if start, end, ok := trafficCycleWindow(windowType, c.cycleDay, loc, now); ok {
			// 未初始化，或已越过存储的 cycle_end，或存储窗口与当前窗口不一致 → 需要回滚
			storedStartT, _ := time.Parse(time.RFC3339, c.cycleStart)
			storedEndT, _ := time.Parse(time.RFC3339, c.cycleEnd)
			baselineMissing := cycleType != "none" && c.baseline <= 0
			needRoll := c.cycleStart == "" || c.cycleEnd == "" || baselineMissing ||
				!storedStartT.Equal(start) || !now.Before(storedEndT)
			if needRoll {
				startStr = start.UTC().Format(time.RFC3339)
				endStr = end.UTC().Format(time.RFC3339)
				setWindow = true
				setBaselineRx = true
				if cycleType != "none" {
					// 未配置周期的主机仍按自然月展示「本期上下行」，但保留
					// traffic_cycle_baseline 为 0，使配额进度条维持累计口径。
					setBaseline = true
					newBaseline = trafficUsedBytesForMode(float64(effRx), float64(effTx), c.limitMode)
				}
			} else if c.baselineRx <= 0 || c.baselineTx <= 0 {
				// 窗口无需回滚，但分方向基线缺失（旧库升级）→ 只补基线。
				setBaselineRx = true
			}
		}

		if !counterChanged && !setBaselineRx && !setBaseline && !setWindow {
			continue
		}

		sets := []string{
			"traffic_carry_rx = ?", "traffic_carry_tx = ?",
			"traffic_last_raw_rx = ?", "traffic_last_raw_tx = ?",
		}
		args := []interface{}{carryRx, carryTx, nextRawRx, nextRawTx}
		if setBaselineRx {
			sets = append(sets, "traffic_cycle_baseline_rx = ?", "traffic_cycle_baseline_tx = ?")
			args = append(args, effRx, effTx)
		}
		if setBaseline {
			sets = append(sets, "traffic_cycle_baseline = ?")
			args = append(args, newBaseline)
		}
		if setWindow {
			sets = append(sets, "traffic_cycle_start = ?", "traffic_cycle_end = ?")
			args = append(args, startStr, endStr)
		}
		// 只有在周期窗口/基线这类「语义状态」变化时才推进 updated_at；
		// 计数器每轮都在增长，若也更新 updated_at 会让它失去「最后配置时间」的含义。
		if setBaselineRx || setBaseline || setWindow {
			sets = append(sets, "updated_at = ?")
			args = append(args, nowStr)
		}
		args = append(args, c.id)
		_, _ = db.ExecContext(ctx, "UPDATE server_accounts SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	}
}

func (s *Service) runPeriodicCollection(ctx context.Context, db *sql.DB) int {
	rows, err := db.QueryContext(ctx, "SELECT id, COALESCE(cached_info, '{}') FROM server_accounts")
	if err != nil {
		return 0
	}
	defer rows.Close()

	type serverMetric struct {
		serverID string
		raw      string
	}
	var list []serverMetric
	for rows.Next() {
		var sm serverMetric
		if err := rows.Scan(&sm.serverID, &sm.raw); err == nil {
			list = append(list, sm)
		}
	}

	collected := 0
	for _, sm := range list {
		var metrics map[string]interface{}
		if err := json.Unmarshal([]byte(sm.raw), &metrics); err != nil || len(metrics) == 0 {
			continue
		}
		if conn, exists := s.engineIO.registry.Get(sm.serverID); exists {
			if metadata := conn.GetMetadata(); len(metadata) > 0 {
				metrics = s.buildInfoStruct(metadata)
			}
		}
		if err := s.persistMetrics(ctx, db, sm.serverID, metrics); err == nil {
			collected++
		}
	}

	if collected > 0 {
		s.lastCollectMu.Lock()
		s.lastCollect = time.Now()
		s.lastCollectMu.Unlock()
	}

	return collected
}

func (s *Service) collectMonitorMetrics(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	collected := s.runPeriodicCollection(r.Context(), db)
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success":   true,
		"collected": collected,
	})
}

func (s *Service) startMetricsCollectorLoop(ctx context.Context) {
	// Wait a moment for database initialization and server startup
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Second):
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	var lastCollected time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		loopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		db, err := s.open(loopCtx)
		if err != nil {
			cancel()
			continue
		}

		// 周期流量基线回滚：每月 1 号自动把基线推进到新周期，使"周期内用量"归零。
		s.syncTrafficCycleBaselines(loopCtx, db)

		// Query monitor config
		var interval int
		var autoStart int
		var retentionDays int
		var logRetentionDays int
		err = db.QueryRowContext(loopCtx, "SELECT COALESCE(metrics_collect_interval, 300), auto_start, COALESCE(metrics_retention_days, 30), COALESCE(log_retention_days, 7) FROM server_monitor_config WHERE id = 1").Scan(&interval, &autoStart, &retentionDays, &logRetentionDays)
		if err != nil {
			db.Close()
			cancel()
			continue
		}

		if autoStart != 1 {
			db.Close()
			cancel()
			continue
		}

		now := time.Now()
		// If it's time to collect
		if lastCollected.IsZero() || now.Sub(lastCollected) >= time.Duration(interval)*time.Second {
			// Trigger collection
			s.runPeriodicCollection(loopCtx, db)
			lastCollected = now

			// 顺带把上一个完整小时的指标固化成小时级 rollup（幂等）。
			// 放在清理之前：先聚合再删原始行，避免删掉后无法回算。
			if err := s.RollupMetrics(loopCtx, db); err != nil {
				applog.Warn(loopCtx, "serveragent", "metrics rollup failed", "error", err.Error())
			}

			// 分批清理过期数据：单批上限避免大表上单次 DELETE 持写锁过久
			// 阻塞其它模块写入（含检查循环自身的后续写入）。
			if retentionDays > 0 {
				clearExpiredHistory(loopCtx, db, "server_metrics_history", "recorded_at", retentionDays)
				clearExpiredHistory(loopCtx, db, "server_network_quality_samples", "checked_at", retentionDays)
				// rollup 表与原始表同保留期：它只是聚合，不该比源数据活得更久。
				clearExpiredHistory(loopCtx, db, rollupTable, "bucket_hour", retentionDays)
			}
			if logRetentionDays > 0 {
				clearExpiredHistory(loopCtx, db, "server_monitor_logs", "checked_at", logRetentionDays)
			}
		}

		db.Close()
		cancel()
	}
}

func (s *Service) getMonitorConfig(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	var id, probeInterval, probeTimeout, logRetentionDays, maxConnections, sessionTimeout, autoStart, metricsCollectInterval, metricsRetentionDays int
	var updatedAt string

	err := db.QueryRowContext(r.Context(), "SELECT id, probe_interval, probe_timeout, log_retention_days, COALESCE(max_connections, 10), COALESCE(session_timeout, 1800), auto_start, COALESCE(metrics_collect_interval, 300), COALESCE(metrics_retention_days, 30), COALESCE(updated_at, '') FROM server_monitor_config WHERE id = 1").
		Scan(&id, &probeInterval, &probeTimeout, &logRetentionDays, &maxConnections, &sessionTimeout, &autoStart, &metricsCollectInterval, &metricsRetentionDays, &updatedAt)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	response.OK(w, map[string]interface{}{
		"id":                       id,
		"probe_interval":           probeInterval,
		"probe_timeout":            probeTimeout,
		"log_retention_days":       logRetentionDays,
		"max_connections":          maxConnections,
		"session_timeout":          sessionTimeout,
		"auto_start":               autoStart == 1,
		"metrics_collect_interval": metricsCollectInterval,
		"metrics_retention_days":   metricsRetentionDays,
		"updated_at":               updatedAt,
	})
}

func (s *Service) updateMonitorConfig(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	var req map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Fetch existing first
	var existing struct {
		probeInterval          int
		probeTimeout           int
		logRetentionDays       int
		maxConnections         int
		sessionTimeout         int
		autoStart              int
		metricsCollectInterval int
		metricsRetentionDays   int
	}
	err := db.QueryRowContext(r.Context(), "SELECT probe_interval, probe_timeout, log_retention_days, COALESCE(max_connections, 10), COALESCE(session_timeout, 1800), auto_start, COALESCE(metrics_collect_interval, 300), COALESCE(metrics_retention_days, 30) FROM server_monitor_config WHERE id = 1").
		Scan(&existing.probeInterval, &existing.probeTimeout, &existing.logRetentionDays, &existing.maxConnections, &existing.sessionTimeout, &existing.autoStart, &existing.metricsCollectInterval, &existing.metricsRetentionDays)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to get config: "+err.Error())
		return
	}

	probeInterval := getIntVal(req, "probe_interval", existing.probeInterval)
	probeTimeout := getIntVal(req, "probe_timeout", existing.probeTimeout)
	logRetentionDays := getIntVal(req, "log_retention_days", existing.logRetentionDays)
	maxConnections := getIntVal(req, "max_connections", existing.maxConnections)
	sessionTimeout := getIntVal(req, "session_timeout", existing.sessionTimeout)
	metricsCollectInterval := getIntVal(req, "metrics_collect_interval", existing.metricsCollectInterval)
	metricsRetentionDays := getIntVal(req, "metrics_retention_days", existing.metricsRetentionDays)

	autoStart := existing.autoStart
	if val, ok := req["auto_start"].(bool); ok {
		if val {
			autoStart = 1
		} else {
			autoStart = 0
		}
	}

	now := time.Now().Format(time.RFC3339)
	_, err = db.ExecContext(r.Context(), `
		UPDATE server_monitor_config
		SET probe_interval = ?, probe_timeout = ?, log_retention_days = ?, max_connections = ?, session_timeout = ?, auto_start = ?, metrics_collect_interval = ?, metrics_retention_days = ?, updated_at = ?
		WHERE id = 1`,
		probeInterval, probeTimeout, logRetentionDays, maxConnections, sessionTimeout, autoStart, metricsCollectInterval, metricsRetentionDays, now,
	)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.getMonitorConfig(w, r, db)
}

func (s *Service) listMonitorLogs(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	q := r.URL.Query()
	serverId := q.Get("serverId")
	status := q.Get("status")
	pageStr := q.Get("page")
	pageSizeStr := q.Get("pageSize")

	page := 1
	if pageStr != "" {
		if p, err := strconv.Atoi(pageStr); err == nil && p > 0 {
			page = p
		}
	}
	pageSize := 50
	if pageSizeStr != "" {
		if ps, err := strconv.Atoi(pageSizeStr); err == nil && ps > 0 {
			pageSize = ps
		}
	}
	offset := (page - 1) * pageSize

	sqlQuery := "SELECT id, server_id, status, response_time, error_message, checked_at FROM server_monitor_logs WHERE 1=1"
	sqlCount := "SELECT COUNT(*) FROM server_monitor_logs WHERE 1=1"
	var params []interface{}

	if serverId != "" {
		sqlQuery += " AND server_id = ?"
		sqlCount += " AND server_id = ?"
		params = append(params, serverId)
	}
	if status != "" {
		sqlQuery += " AND status = ?"
		sqlCount += " AND status = ?"
		params = append(params, status)
	}

	// Count total
	var total int
	err := db.QueryRowContext(r.Context(), sqlCount, params...).Scan(&total)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	sqlQuery += " ORDER BY checked_at DESC LIMIT ? OFFSET ?"
	params = append(params, pageSize, offset)

	rows, err := db.QueryContext(r.Context(), sqlQuery, params...)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	var logs []map[string]interface{}
	for rows.Next() {
		var id int
		var srvID, logStatus, checkedAt string
		var respTime sql.NullInt64
		var errMsg sql.NullString
		err := rows.Scan(&id, &srvID, &logStatus, &respTime, &errMsg, &checkedAt)
		if err != nil {
			response.Error(w, http.StatusInternalServerError, err.Error())
			return
		}

		respVal := interface{}(nil)
		if respTime.Valid {
			respVal = respTime.Int64
		}
		errVal := interface{}(nil)
		if errMsg.Valid {
			errVal = errMsg.String
		}

		logs = append(logs, map[string]interface{}{
			"id":            id,
			"server_id":     srvID,
			"status":        logStatus,
			"response_time": respVal,
			"error_message": errVal,
			"checked_at":    checkedAt,
		})
	}
	if logs == nil {
		logs = []map[string]interface{}{}
	}

	writeLogsWithPagination(w, logs, total, page, pageSize)
}

func writeLogsWithPagination(w http.ResponseWriter, logs []map[string]interface{}, total, page, pageSize int) {
	totalPages := 0
	if pageSize > 0 {
		totalPages = total / pageSize
		if total%pageSize != 0 {
			totalPages++
		}
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"data":    logs,
		"pagination": map[string]interface{}{
			"total":      total,
			"page":       page,
			"pageSize":   pageSize,
			"totalPages": totalPages,
		},
	})
}

// ==========================================
// ACCOUNTS HANDLERS
// ==========================================
