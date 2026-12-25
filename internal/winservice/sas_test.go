package winservice

import (
	"errors"
	"slices"
	"testing"
)

type sasMemory struct {
	value                     uint32
	exists, original, pending bool
	sends, writes, deletes    int
	events                    []string
	sendErr, restoreErr       error
}

func (m *sasMemory) ReadPolicy() (uint32, bool, error) { return m.value, m.exists, nil }
func (m *sasMemory) WritePolicy(v uint32) error {
	m.writes++
	if v == 0 && m.restoreErr != nil {
		return m.restoreErr
	}
	m.value, m.exists = v, true
	return nil
}
func (m *sasMemory) DeletePolicy() error {
	m.deletes++
	if m.restoreErr != nil {
		return m.restoreErr
	}
	m.value, m.exists = 0, false
	return nil
}
func (m *sasMemory) SendSAS(user bool) error {
	if user || !m.exists || (m.value != 1 && m.value != 3) {
		panic("invalid mock call")
	}
	m.sends++
	return m.sendErr
}
func (m *sasMemory) Audit(e string)            { m.events = append(m.events, e) }
func (m *sasMemory) Load() (bool, bool, error) { return m.original, m.pending, nil }
func (m *sasMemory) Save(original bool) error  { m.original, m.pending = original, true; return nil }
func (m *sasMemory) Clear() error              { m.pending = false; return nil }

func TestSASPolicy(t *testing.T) {
	for _, value := range []uint32{1, 3, 2, 4} {
		m := &sasMemory{value: value, exists: true}
		s := SASController{Backend: m, Journal: m, AllowTemporaryPolicy: true}
		err := s.Send()
		ok := value == 1 || value == 3
		if (err == nil) != ok || (m.sends == 1) != ok || m.writes != 0 || m.deletes != 0 || ok && len(m.events) != 1 {
			t.Fatal(value, err, m)
		}
	}
	for _, exists := range []bool{false, true} {
		m := &sasMemory{exists: exists}
		s := SASController{Backend: m, Journal: m}
		if s.Send() == nil || m.sends+m.writes != 0 {
			t.Fatal("temporary grant implicit")
		}
		s.AllowTemporaryPolicy = true
		m.sendErr = errors.New("mock send failed")
		if err := s.Send(); !errors.Is(err, m.sendErr) || m.pending || m.value != 0 || m.exists != exists || m.sends != 1 ||
			!slices.Equal(m.events, []string{"setting temporary SAS policy", "requesting service SAS", "SAS policy restored"}) {
			t.Fatal(err, m)
		}
	}
}
func TestSASReconcileAfterRestoreFailure(t *testing.T) {
	for _, exists := range []bool{true, false} {
		m := &sasMemory{exists: exists, restoreErr: errors.New("restore failed"), sendErr: errors.New("send failed")}
		s := SASController{Backend: m, Journal: m, AllowTemporaryPolicy: true}
		err := s.Send()
		if !errors.Is(err, m.restoreErr) || !errors.Is(err, m.sendErr) || !m.pending || m.value != 1 || len(m.events) != 3 {
			t.Fatal(err, m)
		}
		restarted := SASController{Backend: m, Journal: m}
		if err := restarted.Send(); !errors.Is(err, m.restoreErr) || m.sends != 1 {
			t.Fatal("used stale temporary grant")
		}
		m.restoreErr = nil
		if err := restarted.Reconcile(); err != nil || m.pending || m.value != 0 || m.exists != exists {
			t.Fatal(err, m)
		}
	}
}
func TestSASReconcilePreservesInterveningPolicy(t *testing.T) {
	m := &sasMemory{exists: true, value: 3, pending: true}
	s := SASController{Backend: m, Journal: m}
	if s.Send() == nil || !m.pending || m.writes+m.deletes+m.sends != 0 {
		t.Fatal("overwrote external administrator change")
	}
}
