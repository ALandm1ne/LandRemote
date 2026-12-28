package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const workerStartupFile = "worker-startup-error.json"
const missingSignalMessage = "尚未配置信令服务器，请先停止服务并在「设置 → 网络与信令」完成配置。"

type workerStartupError struct {
	Version    int       `json:"v"`
	Code       string    `json:"code"`
	Message    string    `json:"message"`
	RecordedAt time.Time `json:"recordedAt"`
}

// Only these literal messages may cross the service/desktop boundary.
var workerStartupFailures = []struct {
	cause         error
	code, message string
}{
	{errDirectTLS, "direct-tls", "直连 tcp-tls 监听缺少有效的 direct.crt 或 direct.key 证书文件，请先停止服务并在「设置 → 网络与信令」改为 tcp 或补齐证书。"},
	{errDirectListen, "direct-listen", "直连本机监听端口启动失败（可能被占用），请先停止服务并在「设置 → 网络与信令」检查监听端口。"},
	{errSignalSecret, "signal-secret", "后台系统服务无法读取当前信令令牌，请先停止服务并在「设置 → 网络与信令」重新配置。"},
	{errMissingSignal, "missing-signal", missingSignalMessage},
	{errSignalConfig, "signal-config", "信令配置无效或无法读取，请先停止服务并在「设置 → 网络与信令」检查配置。"},
	{nil, "host-start-failed", "后台系统服务无法启动驻留模块，请先停止服务并检查「设置 → 网络与信令」配置。"},
}

func writeWorkerStartupError(dir string, err error) {
	for _, failure := range workerStartupFailures {
		if failure.cause == nil || errors.Is(err, failure.cause) {
			record := workerStartupError{1, failure.code, failure.message, time.Now().UTC()}
			_ = writePreferenceJSON(filepath.Join(dir, workerStartupFile), ".worker-startup-*", record)
			return
		}
	}
}

func readWorkerStartupError(dir string) (string, bool) {
	f, err := os.Open(filepath.Join(dir, workerStartupFile))
	if err != nil {
		return "", false
	}
	defer f.Close()
	var record workerStartupError
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return "", false
	}
	if _, err := qtFields(data, "v", "code", "message", "recordedAt"); err != nil || decodeQtJSON(data, &record) != nil || record.Version != 1 {
		return "", false
	}
	if age := time.Since(record.RecordedAt); age < 0 || age > 15*time.Minute {
		return "", false
	}
	for _, failure := range workerStartupFailures {
		if record.Code == failure.code && record.Message == failure.message {
			return failure.message, true
		}
	}
	return "", false
}

// SCM can report a successful start after the new worker has already failed.
func clearPriorWorkerStartupError(dir string, startedAt time.Time) {
	if info, err := os.Stat(filepath.Join(dir, workerStartupFile)); err == nil && info.ModTime().Before(startedAt) {
		clearWorkerStartupError(dir)
	}
}

func clearWorkerStartupError(dir string) {
	if dir != "" {
		_ = os.Remove(filepath.Join(dir, workerStartupFile))
	}
}
