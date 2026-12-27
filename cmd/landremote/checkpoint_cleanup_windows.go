package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/transfer"
)

type checkpointScope struct {
	profile, drive, root string
}

// Only the console user may clean up their own files. In particular, never
// use the service's impersonation path, nor a different account via Run As.
func currentCheckpointScope(drive string) (checkpointScope, error) {
	profile, err := interactiveFileManagerProfile()
	if err != nil {
		return checkpointScope{}, err
	}
	var pid uint32
	if thread, _ := windows.GetWindowThreadProcessId(windows.GetShellWindow(), &pid); thread == 0 {
		return checkpointScope{}, transfer.ErrPermissionDenied
	}
	console, err := processUser(pid)
	if err != nil {
		return checkpointScope{}, transfer.ErrPermissionDenied
	}
	for _, token := range []windows.Token{windows.GetCurrentProcessToken(), windows.GetCurrentThreadEffectiveToken()} {
		user, err := token.GetTokenUser()
		if err != nil || !console.User.Sid.Equals(user.User.Sid) {
			return checkpointScope{}, transfer.ErrPermissionDenied
		}
	}
	drives, err := transfer.ReadyDrives(drive)
	if err != nil || drives[drive] == "" {
		return checkpointScope{}, transfer.ErrPathOutsideRoot
	}
	return checkpointScope{profile, drive, drives[drive]}, nil
}

func checkpointCleanupCommand(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	f := flag.NewFlagSet("checkpoint-cleanup", flag.ContinueOnError)
	dir := f.String("directory", "", "local receiving directory")
	interactive := f.Bool("interactive", false, "select and confirm one checkpoint for removal")
	if f.Parse(args) != nil || f.NArg() != 0 || !validLocalFileManagerPath(*dir, false) {
		return errors.New("usage: landremote checkpoint-cleanup --directory DIR [--interactive]")
	}
	return cleanupCheckpoints(ctx, *dir, *interactive, in, out, currentCheckpointScope)
}

func cleanupCheckpoints(ctx context.Context, dir string, interactive bool, in io.Reader, out io.Writer, authorize func(string) (checkpointScope, error)) error {
	target, err := transfer.ParseManagerPath(dir, true)
	if err != nil || target.Drive == "" || !filepath.IsAbs(dir) {
		return transfer.ErrPathOutsideRoot
	}
	scope, err := authorize(target.Drive)
	if err != nil || scope.drive != target.Drive || scope.root != target.Drive+"\\" || scope.profile == "" {
		return transfer.ErrPermissionDenied
	}
	selected, err := localCheckpointStore(dir)
	if err != nil {
		return fmt.Errorf("请在接收机本地选择可访问的接收目录: %w", err)
	}
	defer selected.Close()
	resolve := func(q transfer.ResumeQuery) (*transfer.CheckpointStore, error) {
		current, err := authorize(target.Drive)
		if err != nil || current != scope || ctx.Err() != nil {
			return nil, transfer.ErrPermissionDenied
		}
		// Downloads expose only the basename. Uploads use the host profile
		// or an explicitly authorized drive, never a root from the record.
		if q.TransferID&1 == 0 {
			if filepath.Base(q.RelativePath) != q.RelativePath {
				return nil, transfer.ErrPathOutsideRoot
			}
			return localCheckpointStore(dir)
		}
		path, err := transfer.ParseManagerPath(q.RelativePath, false)
		if err != nil || path.IsComputer() {
			return nil, transfer.ErrPathOutsideRoot
		}
		if path.Drive == "" {
			return transfer.NewCheckpointStore(scope.profile)
		}
		if path.Drive != scope.drive {
			return nil, transfer.ErrPathOutsideRoot
		}
		return transfer.NewDriveCheckpointStore(scope.root, scope.drive)
	}

	previews, err := selected.Checkpoints(ctx, resolve)
	if err != nil {
		return err
	}
	var choices []transfer.CheckpointPreview
	for _, item := range previews {
		if item.Err != nil {
			fmt.Fprintf(out, "保留无法确认的记录（请在接收机本地检查）%v\n", item.Err)
			continue
		}
		choices = append(choices, item)
		r := item.Record
		fmt.Fprintf(out, "[%d] %q  %d/%d bytes  %s\n", len(choices), r.RelativePath, r.ReceivedBytes, r.TotalSize, r.UpdatedAt.Format(time.RFC3339))
	}
	if len(choices) == 0 {
		fmt.Fprintln(out, "没有可清理的非活动断点。")
		return nil
	}
	if !interactive {
		fmt.Fprintln(out, "仅列出断点。若目录无法移动或删除，请在接收机本地添加 --interactive 选择并确认清理一项。")
		return nil
	}

	reader := bufio.NewReader(in)
	fmt.Fprint(out, "输入一项编号，直接回车取消 > ")
	line, err := reader.ReadSlice('\n')
	index, parseErr := strconv.Atoi(strings.TrimSpace(string(line)))
	if err != nil || parseErr != nil || index < 1 || index > len(choices) {
		return nil
	}
	item := choices[index-1]
	r := item.Record
	confirm := "DELETE " + strconv.Itoa(index)
	fmt.Fprintf(out, "确认删除 %q 的 %d 字节断点，请输入 %s > ", r.RelativePath, r.ReceivedBytes, confirm)
	line, err = reader.ReadSlice('\n')
	if err != nil || strings.TrimSpace(string(line)) != confirm || ctx.Err() != nil {
		return nil
	}
	store, err := resolve(r.ResumeQuery)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.Discard(r.ResumeQuery, item); err != nil {
		return err
	}
	fmt.Fprintln(out, "已清理所选断点。")
	return nil
}
