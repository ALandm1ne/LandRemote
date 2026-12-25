package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"landremote/internal/diag"
)

type diagRequest struct {
	Version    int    `json:"v"`
	Op         string `json:"op"`
	URL        string `json:"uploadUrl"`
	Token      string `json:"token"`
	Clear      bool   `json:"clearToken"`
	Path       string `json:"path"`
	Background bool   `json:"background"`
}

type diagPublicConfig struct {
	URL        string `json:"uploadUrl"`
	HasToken   bool   `json:"hasToken"`
	DefaultDir string `json:"defaultExportDir"`
}

func parseDiagRequest(line []byte) (desktopRequest, bool) {
	var a diagRequest
	if len(line) >= 65536 || decodeQtJSON(line, &a) != nil || a.Version != 1 || len(a.Path) > 4096 || len(a.URL) > 4096 || strings.ContainsRune(a.Path, 0) {
		return desktopRequest{}, false
	}
	keys := []string{"v", "op"}
	switch a.Op {
	case "get-diag-config":
	case "set-diag-config":
		if !validUpdateToken(a.Token) || a.Clear && a.Token != "" {
			return desktopRequest{}, false
		}
		keys = append(keys, "uploadUrl", "token", "clearToken")
	case "upload-diag":
		keys = append(keys, "uploadUrl", "background")
	case "export-diag", "reveal-path":
		if a.Op == "reveal-path" && a.Path == "" {
			return desktopRequest{}, false
		}
		if a.Path != "" && !localDiagZip(a.Path) {
			return desktopRequest{}, false
		}
		keys = append(keys, "path")
	default:
		return desktopRequest{}, false
	}
	fields, err := qtFields(line, keys...)
	if err != nil || a.Op == "set-diag-config" && fields["uploadUrl"] == nil {
		return desktopRequest{}, false
	}
	return desktopRequest{Version: 1, Op: a.Op, Diag: &a}, true
}

func localDiagZip(path string) bool {
	return filepath.IsAbs(path) && strings.EqualFold(filepath.Ext(path), ".zip") &&
		!strings.HasPrefix(filepath.ToSlash(path), "//") && !strings.ContainsAny(strings.TrimPrefix(path, filepath.VolumeName(path)), ":\"\r\n")
}

func defaultDiagDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{"Downloads", "Documents"} {
			path := filepath.Join(home, name)
			if st, e := os.Stat(path); e == nil && st.IsDir() {
				return path
			}
		}
	}
	return os.TempDir()
}

// Only the most recent explicit export is revealable. Check the file
// identity again so a replacement or symlink cannot be selected.
type diagExport struct {
	path string
	info os.FileInfo
}

func (d diagExport) matches(path string) bool {
	if d.info == nil || path != d.path || !localDiagZip(path) {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular() && os.SameFile(d.info, st)
}

func (d diagExport) reveal(path string) error {
	root := os.Getenv("SystemRoot")
	if runtime.GOOS != "windows" || !filepath.IsAbs(root) || !d.matches(path) {
		return errors.New("invalid diagnostic export")
	}
	cmd := exec.Command(filepath.Join(root, "explorer.exe"), "/select,", path)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// Qt keeps the single JSONL channel available for disconnect and viewer
// controls. The next ordinary snapshot after completion consumes the receipt.
type diagJob struct {
	cancel context.CancelFunc
	done   chan desktopReply
}

func (b *desktopBridge) takeDiagResult(reply *desktopReply) {
	if b.diagJob == nil {
		return
	}
	select {
	case result := <-b.diagJob.done:
		b.diagJob.cancel()
		b.diagJob = nil
		reply.DiagUpload = result.DiagUpload
		reply.DiagUploadError = result.Message
	default:
	}
}

func diagUploadReply(ctx context.Context, opts diag.Options, url string) desktopReply {
	res, err := uploadDiagnostics(ctx, opts, url, "", "")
	if err != nil {
		msg := "上传失败，请检查上传地址、网络连接和服务器证书。"
		if res.StatusCode != 0 {
			msg = fmt.Sprintf("上传失败（HTTP %d），请检查访问令牌和服务器。", res.StatusCode)
		} else if errors.Is(err, context.DeadlineExceeded) {
			msg = "上传超时，请稍后重试。"
		}
		return idleDesktopReply("diag-error", msg)
	}
	reply := idleDesktopReply("ok", "")
	reply.DiagUpload = &res
	return reply
}

func (b *desktopBridge) handleDiag(ctx context.Context, a diagRequest) desktopReply {
	reply := idleDesktopReply("ok", "")
	fail := func(msg string) desktopReply { return idleDesktopReply("diag-error", msg) }
	switch a.Op {
	case "get-diag-config", "set-diag-config":
		var cfg storedDiagConfig
		var err error
		if a.Op == "get-diag-config" {
			cfg, err = readDiagConfig(b.dir)
		} else {
			cfg, err = saveDiagConfig(b.dir, a.URL, a.Token, a.Clear)
		}
		if err != nil {
			return fail("请检查上传地址、访问令牌和配置文件权限。")
		}
		reply.DiagConfig = &diagPublicConfig{cfg.URL, cfg.Protected != "", defaultDiagDir()}
	case "export-diag", "upload-diag":
		var log string
		if b.model != nil {
			log = b.model.o.hostLog
		}
		opts := diagOptions(b.dir, hostDiagPath(log), b.serviceStatus)
		if a.Op == "export-diag" {
			opts.DefaultDir = defaultDiagDir()
			if a.Path != "" {
				if _, err := os.Lstat(a.Path); !errors.Is(err, os.ErrNotExist) {
					return fail("请选择未使用的 ZIP 文件名。")
				}
			}
			res, err := diag.ExportBundle(opts, a.Path)
			if err != nil {
				return fail("导出失败，请检查保存目录和诊断包大小（上限 5 MiB）。")
			}
			// Windows Lstat can defer the file ID lookup until SameFile.
			// Capture the ID from a handle now, before the first reveal.
			f, err := os.Open(res.Path)
			if err != nil {
				return fail("找不到导出的诊断包。")
			}
			info, err := f.Stat()
			f.Close()
			if err != nil || !info.Mode().IsRegular() {
				return fail("无法验证导出的诊断包。")
			}
			b.lastDiag = diagExport{res.Path, info}
			reply.DiagExport = &res
		} else if b.diagJob != nil {
			return fail("日志正在上传。")
		} else if a.Background {
			jobCtx, cancel := context.WithCancel(ctx)
			job := &diagJob{cancel, make(chan desktopReply, 1)}
			b.diagJob = job
			reply.DiagPending = true
			go func() { job.done <- diagUploadReply(jobCtx, opts, a.URL) }()
		} else {
			return diagUploadReply(ctx, opts, a.URL)
		}
	case "reveal-path":
		if b.lastDiag.reveal(a.Path) != nil {
			return fail("无法打开位置，请重新导出诊断包。")
		}
	}
	return reply
}
