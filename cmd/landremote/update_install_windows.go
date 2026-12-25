package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"landremote/internal/winupdate"
)

type windowsUpdateSupervisor struct {
	installDir, helperPath string
}

func installedUpdateSupervisor() (updateSupervisor, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("无法确定 LandRemote 安装目录")
	}
	dir := filepath.Dir(exe)
	helper := filepath.Join(dir, "landremote-update.exe")
	info, err := os.Stat(helper)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("无法访问更新助手 landremote-update.exe，请检查安装目录")
	}
	return windowsUpdateSupervisor{installDir: dir, helperPath: helper}, nil
}

func (s windowsUpdateSupervisor) Begin(ctx context.Context, req winupdate.TransactionRequest) (updateTransaction, error) {
	req.InstallDir, req.HelperSourcePath = s.installDir, s.helperPath
	defaultDir, err := resolveDefaultStateDir("")
	req.CustomStateDir = err != nil || !strings.EqualFold(comparisonPath(req.StateDir), comparisonPath(defaultDir))
	tx, err := winupdate.BeginTransaction(ctx, req)
	if err != nil {
		return nil, err
	}
	return tx, nil
}
