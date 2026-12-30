package winupdate

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/releasesig"
	"landremote/internal/winsecurestore"
)

// This temporary, single-instance SYSTEM task can only observe and reconcile
// the exact operation. Its command never includes the target or an installer.
const recoveryXML = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
<RegistrationInfo><SecurityDescriptor>O:SYG:SYD:P(A;;FA;;;SY)</SecurityDescriptor></RegistrationInfo>
<Triggers><BootTrigger><Enabled>true</Enabled></BootTrigger></Triggers>
<Principals><Principal id="System"><UserId>S-1-5-18</UserId><RunLevel>HighestAvailable</RunLevel></Principal></Principals>
<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><AllowStartOnDemand>true</AllowStartOnDemand><Enabled>true</Enabled><ExecutionTimeLimit>PT30M</ExecutionTimeLimit></Settings>
<Actions Context="System"><Exec><Command>%s</Command><Arguments>service-recover %s %s</Arguments><WorkingDirectory>%s</WorkingDirectory></Exec></Actions>
</Task>`

func recoveryTask(l serviceLedger) string { return "LandRemote-Recover-" + l.Operation }

func (s *serviceStage) runTask(ctx context.Context, action string, l serviceLedger, extra ...string) error {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := append([]string{"/" + action, "/TN", recoveryTask(l)}, extra...)
	cmd := exec.CommandContext(ctx, filepath.Join(sys, "schtasks.exe"), args...)
	cmd.Dir = s.dir
	cmd.Env, err = serviceEnvironment(s.dir)
	if err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}

func taskDocument(dir string, l serviceLedger) []byte {
	escape := func(s string) string { var b bytes.Buffer; xml.EscapeText(&b, []byte(s)); return b.String() }
	text := fmt.Sprintf(recoveryXML, escape(filepath.Join(dir, recoveryImage)), l.Installation, l.Operation, escape(dir))
	b := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(text)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

type actionElement struct {
	XMLName                              xml.Name
	Command, Arguments, WorkingDirectory string
}

type taskDocumentXML struct {
	XMLName    xml.Name `xml:"Task"`
	Principals []struct {
		UserID string `xml:"UserId"`
	} `xml:"Principals>Principal"`
	Actions struct {
		Items []actionElement `xml:",any"`
	}
	Triggers struct {
		Items []struct {
			XMLName xml.Name
			Enabled string
		} `xml:",any"`
	}
	Settings struct{ Enabled, AllowStartOnDemand, MultipleInstancesPolicy, ExecutionTimeLimit string }
}

func validTaskDocument(raw []byte, dir string, l serviceLedger) bool {
	if len(raw) < 2 || len(raw) > 64<<10 {
		return false
	}
	if binary.LittleEndian.Uint16(raw) == 0xfeff {
		if len(raw)%2 != 0 {
			return false
		}
		units := make([]uint16, (len(raw)-2)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(raw[i*2+2:])
		}
		raw = []byte(string(utf16.Decode(units)))
	}
	var task taskDocumentXML
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	decoder.CharsetReader = func(name string, r io.Reader) (io.Reader, error) {
		if !strings.EqualFold(name, "utf-16") {
			return nil, managedstate.ErrRecovery
		}
		return r, nil
	}
	if decoder.Decode(&task) != nil || task.XMLName.Space != "http://schemas.microsoft.com/windows/2004/02/mit/task" ||
		len(task.Principals) != 1 || task.Principals[0].UserID != "S-1-5-18" ||
		len(task.Triggers.Items) != 1 || task.Triggers.Items[0].XMLName.Local != "BootTrigger" ||
		task.Triggers.Items[0].Enabled != "true" || task.Settings.Enabled != "true" ||
		task.Settings.AllowStartOnDemand != "true" || task.Settings.MultipleInstancesPolicy != "IgnoreNew" ||
		task.Settings.ExecutionTimeLimit != "PT30M" || len(task.Actions.Items) != 1 {
		return false
	}
	a := task.Actions.Items[0]
	return a.XMLName.Local == "Exec" && a.Command == filepath.Join(dir, recoveryImage) &&
		a.Arguments == "service-recover "+l.Installation+" "+l.Operation && a.WorkingDirectory == dir
}

func verifyRecoveryTask(s *serviceStage, l serviceLedger) error {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	f, err := stageOpenSource(filepath.Join(sys, "Tasks", recoveryTask(l)))
	if err != nil {
		return err
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	if _, err = serviceIdentity(h); err != nil || !protectedObject(h, windows.SE_FILE_OBJECT, 0) {
		return managedstate.ErrRecovery
	}
	raw, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil || !validTaskDocument(raw, s.dir, l) {
		return managedstate.ErrRecovery
	}
	return s.checkPath(recoveryImage)
}

func recoveryAlive(s *serviceStage, h windows.Handle, l serviceLedger) error {
	if event, err := windows.WaitForSingleObject(h, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		return managedstate.ErrRecovery
	}
	return verifyRecoveryTask(s, l)
}

func observeHelper(h windows.Handle, name string, start int64) bool {
	actual, err := processStart(h)
	if err != nil || actual != start {
		return false
	}
	var tok windows.Token
	if windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok) != nil {
		return false
	}
	defer tok.Close()
	user, err := tok.GetTokenUser()
	if err != nil || !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return false
	}
	var image [32768]uint16
	n := uint32(len(image))
	return windows.QueryFullProcessImageName(h, 0, &image[0], &n) == nil && strings.EqualFold(windows.UTF16ToString(image[:n]), name)
}

func armRecovery(ctx context.Context, s *serviceStage, l serviceLedger) (windows.Handle, error) {
	payload := taskDocument(s.dir, l)
	if err := s.write(ctx, "recovery.xml", bytes.NewReader(payload), int64(len(payload))); err != nil {
		return 0, err
	}
	if _, err := s.pin("recovery.xml"); err != nil {
		return 0, err
	}
	if err := s.runTask(ctx, "Create", l, "/XML", filepath.Join(s.dir, "recovery.xml")); err != nil {
		return 0, err
	}
	armed := false
	defer func() {
		if !armed {
			_ = s.runTask(context.Background(), "Delete", l, "/F")
		}
	}()
	if err := verifyRecoveryTask(s, l); err != nil {
		return 0, err
	}
	if err := s.runTask(ctx, "Run", l); err != nil {
		return 0, err
	}
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for deadline.Err() == nil {
		f, err := s.pin("recovery.ready")
		if err == nil {
			var raw [12]byte
			if _, err = f.ReadAt(raw[:], 0); err != nil {
				return 0, err
			}
			pid := binary.LittleEndian.Uint32(raw[:])
			start := int64(binary.LittleEndian.Uint64(raw[4:]))
			h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
			if err != nil {
				return 0, err
			}
			if !observeHelper(h, filepath.Join(s.dir, recoveryImage), start) || recoveryAlive(s, h, l) != nil {
				windows.CloseHandle(h)
				return 0, managedstate.ErrRecovery
			}
			armed = true
			return h, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0, deadline.Err()
}

// Copy a limited observation/termination handle to the exact Setup job.
// Recovery holds it until the executor exits; on a crash it explicitly
// terminates the job before reacquiring maintenance and checking files.
func watchExecutor(s *serviceStage, l serviceLedger) error {
	exe, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_DUP_HANDLE, false, l.Executor)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(exe)
	if !observeHelper(exe, filepath.Join(s.dir, applyImage), l.ProcessStart) {
		return managedstate.ErrRecovery
	}
	const queryAndTerminate = 0x0004 | 0x0008
	var job windows.Handle
	if err = windows.DuplicateHandle(exe, windows.Handle(l.Job), windows.CurrentProcess(), &job, queryAndTerminate, false, 0); err != nil {
		return err
	}
	defer windows.CloseHandle(job)
	if err = waitSetupJob(job, time.Now()); err != nil {
		return err
	}
	start, err := processStart(windows.CurrentProcess())
	if err != nil {
		return err
	}
	ready := binary.LittleEndian.AppendUint32(nil, windows.GetCurrentProcessId())
	ready = binary.LittleEndian.AppendUint64(ready, uint64(start))
	if err = s.write(context.Background(), "recovery.ready", bytes.NewReader(ready), int64(len(ready))); err != nil {
		return err
	}
	if event, e := windows.WaitForSingleObject(exe, uint32((20 * time.Minute).Milliseconds())); e != nil || event != windows.WAIT_OBJECT_0 {
		return managedstate.ErrRecovery
	}
	if err = waitSetupJob(job, time.Now()); err == nil {
		return nil
	}
	if err = windows.TerminateJobObject(job, 1); err != nil {
		return err
	}
	return waitSetupJob(job, time.Now().Add(10*time.Second))
}

// No path from this role can invoke Setup, download or renew authorization.
func runServiceRecovery(store *winsecurestore.Store, s *serviceStage, op string) error {
	k, err := privateUpdateKey()
	if err != nil {
		return err
	}
	defer k.Close()
	l, err := loadServiceLedger(k, op)
	if err != nil || l.Installation != store.Binding().InstallationID || l.Running != ServiceUpdateBuild {
		return managedstate.ErrRecovery
	}
	if err = verifyRecoveryTask(s, l); err != nil {
		return err
	}
	if !terminalPhase(l.Phase) {
		prior, err := s.pin("previous.json")
		if err != nil {
			return err
		}
		raw, err := io.ReadAll(io.LimitReader(prior, MaxServiceInventorySize+1))
		if err != nil || serviceDigest(raw) != l.BeforeSHA {
			return managedstate.ErrRecovery
		}
		inv, err := parseServiceInventory(raw, l.Running)
		if err != nil || verifyHelpers(context.Background(), s, inv) != nil {
			return managedstate.ErrRecovery
		}
		// Recovery retains independent read pins until the Setup job has
		// emptied, even when the executor exits unexpectedly.
		for _, name := range append(materialNames(l.Target), releasesig.B2InstallerName(l.Target), "recovery.xml") {
			if _, err = s.pin(name); err != nil {
				return err
			}
		}
		if err = watchExecutor(s, l); err != nil {
			return err
		}
	}
	l, err = loadServiceLedger(k, op)
	if err != nil {
		return err
	}
	if !terminalPhase(l.Phase) {
		check := func() error {
			now, err := loadServiceLedger(k, op)
			if err != nil || now.Digest != l.Digest {
				return managedstate.ErrRecovery
			}
			return nil
		}
		lease, err := store.BeginMaintenance(nil, check, check)
		if err != nil {
			return err
		}
		defer lease.Close()
		switch l.Phase {
		case "reserved", "drained", "committed":
			err = l.record(k, "aborted")
		case "fencing", "stopping":
			err = restoreVerifiedService(k, &l, false)
		case "recovering":
			if l.SetupExit != nil && *l.SetupExit == 3010 {
				err = l.record(k, "reboot_required")
			} else {
				err = restoreVerifiedService(k, &l, true)
			}
		default:
			err = managedstate.ErrRecovery
		}
		if err != nil {
			return errors.Join(err, l.record(k, "repair_required"))
		}
	}
	if l.Phase == "repair_required" || l.Phase == "reboot_required" {
		return managedstate.ErrRecovery
	}
	if err = verifyRecoveryTask(s, l); err != nil {
		return err
	}
	if err = s.runTask(context.Background(), "Delete", l, "/F"); err != nil {
		return err
	}
	s.discard = true
	return nil
}
