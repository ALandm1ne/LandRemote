package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/winupdate"
)

func platformInstallEnvironment(dir string) (env installEnvironment, err error) {
	if env.SessionID, err = winupdate.InteractiveSession(); err != nil {
		return
	}
	if env.StateDirs, err = winupdate.MaintenanceDirs(dir); err != nil {
		return
	}
	env.ServiceDir, env.ServiceRunning, err = winupdate.InstalledServiceDomain()
	if err != nil {
		return
	}
	if len(env.StateDirs) == 2 && (env.ServiceDir == "" ||
		!strings.EqualFold(env.ServiceDir, env.StateDirs[0]) && !strings.EqualFold(env.ServiceDir, env.StateDirs[1])) ||
		len(env.StateDirs) == 1 && env.ServiceDir != "" && !strings.EqualFold(env.ServiceDir, env.StateDirs[0]) {
		return env, errActivityChanged
	}
	return
}

func lastSystemBoot() time.Time { return time.Now().Add(-windows.DurationSinceBoot()) }

func installedServiceDomain() (string, bool, error) { return winupdate.InstalledServiceDomain() }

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
	if winupdate.CheckHelperV2(context.Background(), helper) != nil {
		return nil, errors.New(updateHelperIncompatible)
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
