package controller

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/transfer"
)

const enableTransfer = `{"command":"set_transfer_enabled","enabled":true}`
const transferStatus = `{"command":"transfer_status"}`

func TestTransferRequestValidation(t *testing.T) {
	c := testClient(t, &callbacks{})
	local := filepath.Join(t.TempDir(), "file.txt")
	for _, raw := range []string{
		`{"command":"set_transfer_enabled"}`,
		`{"command":"set_transfer_enabled","enabled":null}`,
		`{"command":"set_transfer_enabled","enabled":"true"}`,
		`{"command":"set_transfer_enabled","enabled":true,"peer_id":"unknown"}`,
		`{"command":"transfer_status","task_id":"1"}`,
		`{"command":"transfer_list_dir","path":null}`,
		`{"command":"transfer_list_dir","path":"C:/../secret"}`,
		`{"command":"transfer_list_dir","path":"//unc/share"}`,
		`{"command":"transfer_cancel","task_id":1}`,
		`{"command":"transfer_cancel","task_id":"01"}`,
		`{"command":"transfer_cancel","task_id":"0"}`,
		`{"command":"transfer_upload","local_path":"content://bad","conflict":"rename"}`,
		`{"command":"transfer_download","local_path":"relative","remote_path":"foo","conflict":"skip"}`,
		fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"remote_dir":"a/../s","conflict":"rename"}`, local),
		fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"conflict":"replace"}`, local),
		fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"remote_dir":null,"conflict":"rename"}`, local),
		fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"conflict":"overwrite","remote_path":"xx"}`, local),
		fmt.Sprintf(`{"command":"transfer_download","local_path":%q,"remote_path":"C:","conflict":"skip"}`, local),
		fmt.Sprintf(`{"command":"transfer_download","local_path":%q,"remote_path":"x"}`, local),
		fmt.Sprintf(`{"command":"transfer_download","local_path":%q,"remote_path":"a/CON","conflict":"skip"}`, local),
		fmt.Sprintf(`{"command":"transfer_download","local_path":%q,"conflict":"skip"}`, local),
	} {
		if got := c.Request(raw); got != invalid {
			t.Errorf("invalid request %s produced %s", raw, got)
		}
	}
	before := c.Request(`{"command":"status"}`)
	if c.nextTransfer || c.Request(enableTransfer) != success || !c.nextTransfer || c.Request(`{"command":"status"}`) != before {
		t.Fatal("default or opt-in changed legacy status")
	}
	if c.Request(`{"command":"set_transfer_enabled","enabled":false}`) != success || c.nextTransfer {
		t.Fatal("could not withdraw opt-in")
	}
	c.sink = newSink(c, c.hardware) // read-only connection
	if c.Request(enableTransfer) != busy || c.nextTransfer {
		t.Fatal("accepted a mid-session opt-in")
	}
	for _, cmd := range []string{
		`{"command":"transfer_list_dir"}`,
		fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"conflict":"rename"}`, local),
		fmt.Sprintf(`{"command":"transfer_download","local_path":%q,"remote_path":"D:/notes.txt","conflict":"rename"}`, local),
		`{"command":"transfer_cancel","task_id":"1"}`,
	} {
		if got := c.Request(cmd); got != transferUnavailable {
			t.Fatal(got)
		}
	}
	if got := c.Request(transferStatus); got != `{"ok":true,"available":false,"tasks":[]}` {
		t.Fatal(got)
	}
	if err := c.Close(); err != nil || c.Request(enableTransfer) != closed || c.Request(transferStatus) != closed {
		t.Fatal("closed request fence")
	}
}

type silentTransferChannel struct {
	text chan transfer.ControlV2
}

func (d silentTransferChannel) SendText(s string) error {
	var c transfer.ControlV2
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		return err
	}
	d.text <- c
	return nil
}
func (silentTransferChannel) Send([]byte) error                    { return nil }
func (silentTransferChannel) BufferedAmount() uint64               { return 0 }
func (silentTransferChannel) SetBufferedAmountLowThreshold(uint64) {}
func (silentTransferChannel) OnBufferedAmountLow(func())           {}

func transferHarness(t *testing.T) (*Client, *transferControl, chan transfer.ControlV2) {
	t.Helper()
	c := testClient(t, &callbacks{})
	c.foreground = true
	c.sink = newSink(c, c.hardware)
	c.sink.control = true
	files := newTransferControl(c.ctx, "pair")
	t.Cleanup(files.close)
	c.sink.transfer = files
	text := make(chan transfer.ControlV2, 16)
	files.dc = silentTransferChannel{text}
	files.bound = func() bool { return true }
	files.available, files.prepare = true, true
	return c, files, text
}

func TestTransferQueueAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, files, text := transferHarness(t)
		dir := t.TempDir()
		download := func(name string) string {
			return fmt.Sprintf(`{"command":"transfer_download","remote_path":"D:/folder/data.bin","local_path":%q,"conflict":"overwrite"}`, filepath.Join(dir, name))
		}
		var queued struct {
			ID string `json:"task_id"`
		}
		if reply := c.Request(download("private.bin")); !strings.Contains(reply, `"task_id"`) {
			t.Fatal(reply)
		}
		synctest.Wait()
		pull := <-text
		if pull.Op != "pull" || pull.TransferID == 0 || pull.TransferID%2 != 0 || len(pull.Attempt) != 32 || pull.RemotePath != "D:/folder/data.bin" {
			t.Fatal(pull)
		}
		if got := c.Request(download("private.bin")); got != busy {
			t.Fatal("duplicate checkpoint admitted", got)
		}
		if json.Unmarshal([]byte(c.Request(download("second.bin"))), &queued) != nil || queued.ID == "" {
			t.Fatal("second task not queued")
		}
		cancel := fmt.Sprintf(`{"command":"transfer_cancel","task_id":%q}`, queued.ID)
		if c.Request(cancel) != success || c.Request(cancel) != `{"ok":false,"error":"task_not_found"}` {
			t.Fatal("queued cancellation")
		}
		// Old attempt reports cannot extend this attempt's deadline.
		time.Sleep(transferIdle - time.Second)
		files.onControl(transfer.ControlV2{Op: "prepare_progress_v1", TransferID: pull.TransferID, Attempt: "stale", Hashed: 4, Total: 5})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		stop := <-text
		if stop.Op != "pull_stop" || stop.Cancel || stop.Attempt != pull.Attempt || stop.TransferID != pull.TransferID {
			t.Fatal(stop)
		}
		s := c.Request(transferStatus)
		if !strings.Contains(s, `"error":"transfer_timeout"`) || !strings.Contains(s, `"state":"canceled"`) || len(text) != 0 {
			t.Fatal(s)
		}
	})
}

func TestTransferRefusesUnrequestedDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, files, text := transferHarness(t)
		dir := t.TempDir()
		dest := filepath.Join(dir, "original")
		if err := os.WriteFile(dest, []byte("preserve"), 0600); err != nil {
			t.Fatal(err)
		}
		c.Request(fmt.Sprintf(`{"command":"transfer_download","remote_path":"file.bin","local_path":%q,"conflict":"skip"}`, dest))
		synctest.Wait()
		pull := <-text
		files.onControl(transfer.ControlV2{Op: "prepare_ack_v1", TransferID: pull.TransferID, Attempt: pull.Attempt})
		q := transfer.ResumeQuery{TransferID: pull.TransferID, FileID: 1, RelativePath: "host-private.bin", ConflictPolicy: transfer.ConflictOverwrite, FinalSHA256: strings.Repeat("a", 64)}
		body, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		packet := transfer.CancelFrameV2(pull.TransferID)
		packet[1] = byte(transfer.ResumeQueryFrame)
		files.onMessage(webrtc.DataChannelMessage{Data: append(packet, body...)})
		synctest.Wait()
		got := c.Request(transferStatus)
		if strings.Contains(got, "host-private") || !strings.Contains(got, `"error":"transfer_failed"`) {
			t.Fatal(got)
		}
		entries, err := os.ReadDir(dir)
		b, readErr := os.ReadFile(dest)
		if err != nil || readErr != nil || len(entries) != 1 || string(b) != "preserve" {
			t.Fatal("unexpected write from unsolicited query")
		}
	})
}

func TestTransferCheckpointIdentity(t *testing.T) {
	task := &transferTask{info: transferInfo{Direction: "upload", LocalPath: "sandbox/file", RemotePath: "D:/data/file"}}
	files := &transferControl{namespace: "pair"}
	id := files.checkpointID(task)
	if id%2 != 1 || (&transferControl{namespace: "pair"}).checkpointID(task) != id || (&transferControl{namespace: "other"}).checkpointID(task) == id {
		t.Fatal("upload checkpoint did not follow the pairing")
	}
	task.policy = transfer.ConflictOverwrite
	if files.checkpointID(task) == id {
		t.Fatal("policy change reused old checkpoint")
	}
	task.info.Direction = "download"
	if files.checkpointID(task)%2 != 0 {
		t.Fatal("wrong pull ID parity")
	}
}

func TestTransferShutdownAndLocalError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, files, text := transferHarness(t)
		dir := t.TempDir()
		upload := fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"conflict":"rename"}`, filepath.Join(dir, "missing.bin"))
		c.Request(upload)
		synctest.Wait()
		var status struct{ Tasks []transferInfo }
		if json.Unmarshal([]byte(c.Request(transferStatus)), &status) != nil || len(status.Tasks) != 1 ||
			status.Tasks[0].State != "failed" || status.Tasks[0].Error != "transfer_failed" || len(text) != 0 {
			t.Fatalf("bad local error %+v", status)
		}
		for _, name := range []string{"first", "second"} {
			c.Request(fmt.Sprintf(`{"command":"transfer_download","remote_path":"a.txt","local_path":%q,"conflict":"rename"}`, filepath.Join(dir, name)))
		}
		synctest.Wait()
		if len(text) != 1 || (<-text).Op != "pull" {
			t.Fatal("downloads were not serialized")
		}
		if err := c.SetForeground(false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		awaitSignal(t, files.done)
		if strings.Count(files.status(), `"error":"transfer_unavailable"`) != 2 || len(text) != 0 {
			t.Fatalf("pending tasks survived shutdown %s", files.status())
		}
		if got := c.Request(transferStatus); got != `{"ok":true,"available":false,"tasks":[]}` {
			t.Fatal(got)
		}
	})
}
