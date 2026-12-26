package serveragent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/iwvw/api-monitor/backend-go/internal/bitiful"
)

const bitifulTransferExpireSeconds = 1800
const bitifulMaxTimeout = 30 * time.Minute

// copyAgentFileViaBitiful 走 Bitiful Simul-Transfer：
// 源 Agent 直接 PUT 到第三方对象存储，目标 Agent 同时 GET 并流式落盘，
// 面板只负责预签名与任务协调，不转发文件字节。
func (s *Service) copyAgentFileViaBitiful(
	ctx context.Context,
	srcServerID, srcPath, dstServerID, dstPath string,
	opts AgentCopyOptions,
	timeout time.Duration,
) (int64, int64, error) {
	if s.bitiful == nil {
		return 0, 0, fmt.Errorf("Bitiful 预签名客户端未配置")
	}
	if opts.SourceRealPath {
		return 0, 0, fmt.Errorf("Bitiful 传输仅支持源主机沙箱路径（sourceRealPath=false）；真实绝对路径请改用默认 panel-relay")
	}
	root, err := s.statAgentPath(ctx, srcServerID, srcPath, false)
	if err != nil {
		return 0, 0, fmt.Errorf("读取源路径失败: %w", err)
	}
	if root.IsDirectory {
		return 0, 0, fmt.Errorf("Bitiful 即传即收仅支持单文件；目录请改用默认 panel-relay")
	}
	if !root.IsFile {
		return 0, 0, fmt.Errorf("源路径不是普通文件")
	}
	if root.Size <= 0 {
		return 0, 0, fmt.Errorf("Bitiful 传输不支持空文件")
	}
	if root.Size > bitiful.MaxFileSize {
		return 0, 0, fmt.Errorf("文件过大：Bitiful 单文件上限 %d 字节", bitiful.MaxFileSize)
	}
	if timeout <= 0 || timeout > bitifulMaxTimeout {
		timeout = bitifulMaxTimeout
	}

	filename := srcPath
	if idx := strings.LastIndexAny(filename, "/\\"); idx >= 0 {
		filename = filename[idx+1:]
	}
	presign, err := s.bitiful.Presign(ctx, bitiful.PresignOptions{
		Key:                  bitiful.NewObjectKey(filename),
		ContentLength:        root.Size,
		NoWaitSeconds:        bitiful.DefaultNoWaitSeconds,
		MaxRequests:          bitiful.DefaultMaxRequests,
		ExpireSeconds:        bitifulTransferExpireSeconds,
		LimitRateBytesPerSec: bitiful.DefaultLimitRate,
		ForceDownload:        true,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("获取 Bitiful 预签名链接失败: %w", err)
	}

	tmpPath := fmt.Sprintf("%s.apitmp.%d", strings.TrimRight(dstPath, "/"), time.Now().UnixNano())
	cleanupTmp := func() {
		_ = s.RemoveAgentPath(dstServerID, tmpPath, false, opts.TargetRealPath)
	}
	transferCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	uploadErrCh := make(chan error, 1)
	go func() {
		uploadErrCh <- s.UploadAgentFileToURL(transferCtx, srcServerID, srcPath, presign.PutURL, timeout)
	}()
	fetchErrCh := make(chan error, 1)
	go func() {
		// 目标 GET 可能在源 PUT 刚发出时到达，Bitiful 的 no-wait 会等待；
		// 若仍因竞态失败，在源上传尚未出错的前提下重试一次。
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			_, fetchErr := s.FetchURLToAgentFile(transferCtx, dstServerID, presign.GetURL, tmpPath, opts.TargetRealPath, timeout)
			if fetchErr == nil {
				fetchErrCh <- nil
				return
			}
			lastErr = fetchErr
			if attempt == 0 {
				select {
				case <-transferCtx.Done():
					fetchErrCh <- lastErr
					return
				case <-time.After(time.Second):
				}
			}
		}
		fetchErrCh <- lastErr
	}()

	var uploadErr, fetchErr error
	uploadDone, fetchDone := false, false
	for !uploadDone || !fetchDone {
		select {
		case uploadErr = <-uploadErrCh:
			uploadDone = true
			if uploadErr != nil {
				cancel()
			}
		case fetchErr = <-fetchErrCh:
			fetchDone = true
			if fetchErr != nil {
				cancel()
			}
		}
	}
	if uploadErr != nil || fetchErr != nil {
		cleanupTmp()
		if uploadErr != nil && fetchErr != nil {
			return 0, 0, fmt.Errorf("Bitiful 传输失败：源上传失败（%v），目标下载失败（%v）", uploadErr, fetchErr)
		}
		if uploadErr != nil {
			return 0, 0, fmt.Errorf("Bitiful 传输源上传失败: %w", uploadErr)
		}
		return 0, 0, fmt.Errorf("Bitiful 传输目标下载失败: %w", fetchErr)
	}

	targetSize, exists, err := s.AgentFileExistsMode(ctx, dstServerID, tmpPath, opts.TargetRealPath)
	if err != nil || !exists {
		cleanupTmp()
		if err == nil {
			err = fmt.Errorf("目标临时文件不存在")
		}
		return 0, 0, fmt.Errorf("校验目标文件失败: %w", err)
	}
	if targetSize != root.Size {
		cleanupTmp()
		return 0, 0, fmt.Errorf("Bitiful 传输大小不一致：源 %d 字节，目标 %d 字节", root.Size, targetSize)
	}
	if opts.Verify {
		srcHash, err := s.hashAgentFile(ctx, srcServerID, srcPath, false)
		if err != nil {
			cleanupTmp()
			return 0, 0, fmt.Errorf("计算源文件 sha256 失败: %w", err)
		}
		dstHash, err := s.hashAgentFile(ctx, dstServerID, tmpPath, opts.TargetRealPath)
		if err != nil {
			cleanupTmp()
			return 0, 0, fmt.Errorf("计算目标文件 sha256 失败: %w", err)
		}
		if !strings.EqualFold(srcHash, dstHash) {
			cleanupTmp()
			return 0, 0, fmt.Errorf("sha256 校验失败：源 %s，目标 %s", srcHash, dstHash)
		}
	}
	if opts.Backup {
		if _, exists, _ := s.AgentFileExistsMode(ctx, dstServerID, dstPath, opts.TargetRealPath); exists {
			bakPath := fmt.Sprintf("%s.bak-%d", strings.TrimRight(dstPath, "/"), time.Now().Unix())
			if err := s.RenameAgentPath(dstServerID, dstPath, bakPath, opts.TargetRealPath); err != nil {
				cleanupTmp()
				return 0, 0, fmt.Errorf("备份目标文件失败: %w", err)
			}
		}
	}
	if err := s.RenameAgentPath(dstServerID, tmpPath, dstPath, opts.TargetRealPath); err != nil {
		cleanupTmp()
		return 0, 0, fmt.Errorf("临时文件落位失败: %w", err)
	}
	return 1, root.Size, nil
}
