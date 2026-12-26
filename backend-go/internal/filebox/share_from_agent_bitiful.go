package filebox

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/bitiful"
	"github.com/iwvw/api-monitor/backend-go/internal/response"
)

const bitifulShareMaxExpiryHours = 0.5

// shareFromAgentBitiful 让源 Agent 直传 Bitiful S3，并在上传完成前就返回
// 文件柜分享链接。文件柜下载端点会 302 到 Bitiful 的 GET 链接；Bitiful 的
// no-wait 能力允许接收方在源端仍在 PUT 时边下边收。
func (s *Service) shareFromAgentBitiful(
	w http.ResponseWriter,
	r *http.Request,
	payload shareFromAgentRequest,
	filename, mimeType string,
	size int64,
) {
	if s.bitiful == nil {
		response.Error(w, http.StatusServiceUnavailable, "bitiful client not configured")
		return
	}
	if s.agentUploader == nil || !s.agentUploader.SupportsAgentFileUpload(payload.ServerID) {
		response.Error(w, http.StatusBadRequest, "source agent does not support direct upload (file_upload_url_v1); use storageTarget=auto or local")
		return
	}
	if size > bitiful.MaxFileSize {
		response.Error(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file too large for bitiful, max %d bytes", bitiful.MaxFileSize))
		return
	}
	expiryHours, err := parseBitifulShareExpiry(payload.Expiry)
	if err != nil {
		response.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	maxDownloads := parseNonNegativeInt64(payload.MaxDownloads)
	if maxDownloads == 0 || maxDownloads > 2 {
		maxDownloads = 2
	}
	accessPassword := payload.AccessPassword
	if accessPassword == "" {
		accessPassword = payload.Password
	}
	burn := parseBool(payload.BurnAfterReading)
	if burn {
		// Bitiful 的 GET 签名链接一旦签发无法撤回，面板删除条目并不能阻止持有直链的人
		// 继续下载；拒绝该组合，避免返回虚假的「阅后即焚」保障。
		response.Error(w, http.StatusBadRequest, "burn_after_reading is not supported for bitiful streaming shares; use default storage target")
		return
	}

	code, err := s.GenerateCode(r.Context(), defaultCodeLength)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	expireSeconds := int(expiryHours * float64(time.Hour/time.Second))
	if expireSeconds <= 0 {
		expireSeconds = 1
	}
	presign, err := s.bitiful.Presign(r.Context(), bitiful.PresignOptions{
		Key:                  bitiful.NewObjectKey(filename),
		ContentLength:        size,
		NoWaitSeconds:        bitiful.DefaultNoWaitSeconds,
		MaxRequests:          int(maxDownloads),
		ExpireSeconds:        expireSeconds,
		LimitRateBytesPerSec: bitiful.DefaultLimitRate,
		ForceDownload:        true,
	})
	if err != nil {
		response.Error(w, http.StatusBadGateway, fmt.Sprintf("failed to create bitiful presigned url: %v", err))
		return
	}

	now := time.Now().UnixMilli()
	expiry := expiryTime(now, expiryHours)
	passwordHash, err := hashAccessPassword(accessPassword)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	metadataJSON, err := json.Marshal(map[string]interface{}{
		"bitifulUploadState": "uploading",
		"bitifulExpiresAt":   expiry,
	})
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	db, err := s.open(r.Context())
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, err = db.ExecContext(r.Context(), `
		INSERT INTO filebox_entries (
			code, type, original_name, filename, path, mimetype, size, created_at, expiry,
			burn_after_reading, max_downloads, access_password_hash, metadata_json,
			storage_type, server_id, remote_path
		) VALUES (?, 'file', ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, 'bitiful', ?, ?)
	`, code, filename, filename, nullString(mimeType), size, now, expiry,
		boolInt(burn), maxDownloads, passwordHash, string(metadataJSON),
		payload.ServerID, presign.GetURL)
	if err != nil {
		_ = db.Close()
		response.Error(w, http.StatusInternalServerError, fmt.Sprintf("failed to create filebox share: %v", err))
		return
	}
	_ = db.Close()

	entry, err := s.GetEntry(r.Context(), code, true)
	if err != nil || entry == nil {
		response.Error(w, http.StatusInternalServerError, "failed to load created share")
		return
	}

	// 上传必须脱离请求上下文：响应返回后 r.Context 会立刻取消。
	go s.runBitifulAgentUpload(code, payload.ServerID, payload.RemotePath, presign.PutURL)

	base := strings.TrimRight(s.loadPublicAPIURL(r.Context()), "/")
	if base == "" {
		base = requestOrigin(r)
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"success":     true,
		"code":        entry.Code,
		"data":        publicEntry(entry),
		"shareUrl":    base + "/share/" + entry.Code,
		"directUrl":   base + "/api/filebox/d/" + entry.Code,
		"storageType": "bitiful",
		"streaming":   true,
		"uploadState": "uploading",
		"expiresAt":   entry.Expiry,
		"note":        "上传已开始，分享链接立即可用（Bitiful 即传即收）；文件经过第三方公共预签名服务，链接有效期不超过 30 分钟、最多 2 次下载；302 后的 Bitiful 临时链接具 bearer 属性，访问密码只在面板下载端点生效，请勿转发临时链接。",
	})
}

func parseBitifulShareExpiry(value string) (float64, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return bitifulShareMaxExpiryHours, nil
	}
	if trimmed == "0" || strings.EqualFold(trimmed, "permanent") || strings.EqualFold(trimmed, "forever") {
		return 0, fmt.Errorf("bitiful streaming share cannot be permanent")
	}
	hours, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || hours <= 0 {
		return 0, fmt.Errorf("invalid expiry for bitiful share")
	}
	if hours > bitifulShareMaxExpiryHours {
		return 0, fmt.Errorf("bitiful streaming link expires in at most %.1f hours", bitifulShareMaxExpiryHours)
	}
	return hours, nil
}

func (s *Service) runBitifulAgentUpload(code, serverID, remotePath, putURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	state := "completed"
	errMsg := ""
	if err := s.agentUploader.UploadAgentFileToURL(ctx, serverID, remotePath, putURL, 30*time.Minute); err != nil {
		state = "failed"
		errMsg = err.Error()
	}
	s.updateBitifulUploadState(context.Background(), code, state, errMsg)
}

func (s *Service) updateBitifulUploadState(ctx context.Context, code, state, errMsg string) {
	db, err := s.open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	var raw sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT metadata_json FROM filebox_entries WHERE code = ?`, code).Scan(&raw); err != nil {
		return
	}
	metadata := parseObject(raw.String)
	if metadata == nil {
		metadata = map[string]interface{}{}
	}
	metadata["bitifulUploadState"] = state
	if errMsg != "" {
		if len(errMsg) > 500 {
			errMsg = errMsg[:500]
		}
		metadata["bitifulUploadError"] = errMsg
	} else {
		delete(metadata, "bitifulUploadError")
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return
	}
	_, _ = db.ExecContext(ctx, `UPDATE filebox_entries SET metadata_json = ? WHERE code = ?`, string(encoded), code)
}
