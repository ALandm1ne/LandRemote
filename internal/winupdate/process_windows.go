package winupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processSet map[uint32]windows.Handle

func (p processSet) add(pids []uint32) error {
	for _, pid := range pids {
		if _, ok := p[pid]; ok {
			continue
		}
		if pid == 0 || pid == windows.GetCurrentProcessId() || len(p) >= 64 {
			return errors.New("invalid watched process")
		}
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
		if err != nil {
			// A late worker may have already exited during the drain.
			if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
				continue
			}
			return fmt.Errorf("open watched process: %w", err)
		}
		p[pid] = h
	}
	return nil
}

func (p processSet) close() {
	for _, h := range p {
		windows.CloseHandle(h)
	}
}

func (p processSet) wait(timeout time.Duration) error {
	if len(p) == 0 {
		return nil
	}
	handles := make([]windows.Handle, 0, len(p))
	for _, h := range p {
		handles = append(handles, h)
	}
	event, err := windows.WaitForMultipleObjects(handles, true, uint32(timeout.Milliseconds()))
	if err != nil {
		return err
	}
	if event != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("waiting for desktop exit: %w", context.DeadlineExceeded)
	}
	return nil
}

var setupArgs = []string{
	"/VERYSILENT", "/SUPPRESSMSGBOXES", "/SP-", "/NORESTART",
	"/NORESTARTAPPLICATIONS", "/NOCLOSEAPPLICATIONS", "/SUPERVISEDUPDATE", "/RESTARTEXITCODE=3010",
	"/MERGETASKS=!desktopicon",
}

func setupEnvironment(dir string) ([]uint16, error) {
	const key = "LANDREMOTE_UPDATE_STATE_DIR="
	var block []uint16
	for _, entry := range os.Environ() {
		if len(entry) >= len(key) && strings.EqualFold(entry[:len(key)], key) {
			continue
		}
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, encoded...)
	}
	value, err := windows.UTF16FromString(key + dir)
	if err != nil {
		return nil, err
	}
	return append(append(block, value...), 0), nil
}

// Setup may unpack a second executable. The outer process exiting alone is
// insufficient to release the pinned installer or begin service recovery.
func waitSetupJob(job windows.Handle, deadline time.Time) error {
	// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION (not exported by x/sys).
	var accounting struct {
		UserTime, KernelTime, PeriodUserTime, PeriodKernelTime int64
		Faults, Total, Active, Terminated                      uint32
	}
	for {
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
			return err
		}
		if accounting.Active == 0 {
			return nil
		}
		left := time.Until(deadline)
		if left <= 0 {
			return context.DeadlineExceeded
		}
		time.Sleep(min(25*time.Millisecond, left))
	}
}

// Start suspended so Inno's unpacked child also belongs to the job. A
// timeout must not leave a second Setup running during service recovery.
func runSetup(path, stateDir string, args []string, timeout time.Duration) (uint32, error) {
	env, err := setupEnvironment(stateDir)
	if err != nil {
		return 0, err
	}
	job, err := setupJob()
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(job)
	return startSetup(path, args, timeout, env, job, nil, nil)
}

func setupJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		return 0, err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func startSetup(path string, args []string, timeout time.Duration, env []uint16, job windows.Handle, pinned *os.File, beforeResume func(windows.Handle) error) (uint32, error) {
	exe, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{path}, args...)))
	if err != nil {
		return 0, err
	}
	cwd, err := windows.UTF16PtrFromString(filepath.Dir(path))
	if err != nil {
		return 0, err
	}
	var si windows.StartupInfoEx
	si.Cb = uint32(unsafe.Sizeof(si.StartupInfo))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED)
	if pinned != nil {
		// PROC_THREAD_ATTRIBUTE_JOB_LIST (winbase.h). Associate at creation
		// so even a crash before ResumeThread leaves no untracked process.
		const jobList = 0x0002000d
		attrs, err := windows.NewProcThreadAttributeList(1)
		if err != nil {
			return 0, err
		}
		defer attrs.Delete()
		if err = attrs.Update(jobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
			return 0, err
		}
		si.Cb = uint32(unsafe.Sizeof(si))
		si.ProcThreadAttributeList = attrs.List()
		flags |= windows.EXTENDED_STARTUPINFO_PRESENT
	}
	if err = windows.CreateProcess(exe, line, nil, nil, false, flags, &env[0], cwd, &si.StartupInfo, &pi); err != nil {
		return 0, err
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)
	if pinned == nil {
		err = windows.AssignProcessToJobObject(job, pi.Process)
	}
	if err != nil {
		stopErr := windows.TerminateProcess(pi.Process, 1)
		event, waitErr := windows.WaitForSingleObject(pi.Process, 5000)
		if waitErr == nil && event != windows.WAIT_OBJECT_0 {
			waitErr = context.DeadlineExceeded
		}
		return 0, errors.Join(err, stopErr, waitErr)
	}
	stopJob := func(cause error) (uint32, error) {
		stopErr := windows.TerminateJobObject(job, 1)
		return 0, errors.Join(cause, stopErr, waitSetupJob(job, time.Now().Add(5*time.Second)))
	}
	if pinned != nil {
		if err := confirmSetupImage(pi.Process, pinned); err != nil {
			return stopJob(err)
		}
		if beforeResume == nil {
			return stopJob(errors.New("missing service installation journal"))
		}
		if err := beforeResume(pi.Process); err != nil {
			return stopJob(err)
		}
	}
	deadline := time.Now().Add(timeout)
	if _, err = windows.ResumeThread(pi.Thread); err != nil {
		return stopJob(err)
	}
	event, err := windows.WaitForSingleObject(pi.Process, uint32(timeout.Milliseconds()))
	if err != nil {
		return stopJob(err)
	}
	if event != windows.WAIT_OBJECT_0 {
		return stopJob(fmt.Errorf("Setup timeout: %w", context.DeadlineExceeded))
	}
	if err := waitSetupJob(job, deadline); err != nil {
		return stopJob(err)
	}
	var code uint32
	err = windows.GetExitCodeProcess(pi.Process, &code)
	return code, err
}
