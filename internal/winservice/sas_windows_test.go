//go:build windows

package winservice

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

func TestNewWindowsSASBackendIsLazy(t *testing.T) {
	var events []string
	b := NewWindowsSASBackend(func(ev string) { events = append(events, ev) })
	if b == nil {
		t.Fatal("nil backend")
	}
	b.Audit("probe")
	if !slices.Equal(events, []string{"probe"}) {
		t.Fatalf("audit events = %v", events)
	}
}

func TestWindowsSASBackendInjectedOps(t *testing.T) {
	var policy uint32
	exists := false
	var sent []bool
	var audits []string

	b := &WindowsSASBackend{
		ops: sasOps{
			readPolicy: func() (uint32, bool, error) { return policy, exists, nil },
			writePolicy: func(v uint32) error {
				policy = v
				exists = true
				return nil
			},
			deletePolicy: func() error {
				policy = 0
				exists = false
				return nil
			},
			sendSAS: func(asUser bool) error {
				sent = append(sent, asUser)
				return nil
			},
			audit: func(ev string) { audits = append(audits, ev) },
		},
	}

	j := &FilePolicyJournal{Path: filepath.Join(t.TempDir(), "sas-journal.json")}
	c := &SASController{Backend: b, Journal: j, AllowTemporaryPolicy: true}

	// Absent policy -> temporary 1 -> SendSAS(false) -> deleted.
	if err := c.Send(); err != nil {
		t.Fatalf("Send absent: %v", err)
	}
	if exists || !slices.Equal(sent, []bool{false}) {
		t.Fatalf("absent flow exists=%t sent=%v", exists, sent)
	}

	// Existing 0 -> temporary 1 -> SendSAS(false) -> restored to 0.
	exists, policy = true, 0
	if err := c.Send(); err != nil {
		t.Fatalf("Send zero: %v", err)
	}
	if !exists || policy != 0 || len(sent) != 2 {
		t.Fatalf("zero flow exists=%t policy=%d sent=%v", exists, policy, sent)
	}

	// Error propagation from backend ops.
	failErr := errors.New("boom")
	broken := &WindowsSASBackend{ops: sasOps{
		readPolicy: func() (uint32, bool, error) { return 0, false, failErr },
	}}
	if _, _, err := broken.ReadPolicy(); !errors.Is(err, failErr) {
		t.Fatalf("ReadPolicy err = %v", err)
	}
	if err := (&WindowsSASBackend{}).SendSAS(false); err == nil {
		t.Fatal("nil ops SendSAS succeeded")
	}
}
