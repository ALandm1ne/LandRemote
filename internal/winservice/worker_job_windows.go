package winservice

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Never reopen a worker by PID. Both pieces of evidence and all subsequent
// waits come from the process handle returned by CreateProcessAsUser.
func workerProcessIdentity(proc windows.Handle) (uint32, uint64, error) {
	pid, err := windows.GetProcessId(proc)
	if err != nil {
		return 0, 0, err
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(proc, &created, &exited, &kernel, &user); err != nil {
		return 0, 0, err
	}
	return pid, uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), nil
}

// The suspended worker joins before running any user code. Closing the job
// fences descendants on service death, but supplies no exit proof or ACK.
func createWorkerJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}
