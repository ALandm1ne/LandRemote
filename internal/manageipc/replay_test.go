package manageipc

import (
	"bytes"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplayAndRevision(t *testing.T) {
	t.Run("sequences", testHandshakeAndSequence)
	now := time.Unix(1_700_000_000, 0)
	key := [32]byte{1, 2, 3}
	l, err := NewReplay(key, nil)
	check(t, err, nil)
	actor := Binding{Caller: "operator-logon-process", Target: "installation:policy", Approver: "approval-process"}
	id, err := l.Issue(actor.Caller, now)
	check(t, err, nil)
	a, b := sessions(t, Admin, false)
	var buf bytes.Buffer
	request := Request{Operation: "policy.allow", OperationID: id, IfRevision: new(uint64(7)), Body: encoded(t, Approval{NewID(), NewNonce()})}
	check(t, a.WriteRequest(&buf, ToServer, request), nil)
	cmd, err := b.ReadRequest(&buf, ToServer)
	check(t, err, nil)
	_, _, err = l.Begin(cmd, actor, 8, now)
	check(t, err, ErrConflict)
	denied := actor
	denied.Caller = "different-logon"
	_, _, err = l.Begin(cmd, denied, 7, now)
	check(t, err, ErrAccessDenied)
	first, result, err := l.Begin(cmd, actor, 7, now)
	check(t, err, nil)
	if result != nil || first == nil {
		t.Fatal("expected new transaction")
	}
	_, _, err = l.Begin(cmd, actor, 7, now)
	check(t, err, ErrPending)
	var page []Receipt
	saved, err := first.Commit(9, 8, "ok", now, func(receipts []Receipt) error { page = receipts; return nil })
	check(t, err, nil)
	if len(page) != 1 || page[0] != saved || saved.Revision != 8 || saved.Generation != 9 || saved.OperationID != id {
		t.Fatal("receipt not in generation")
	}
	if bytes.Contains(encoded(t, page), []byte(cmd.Body.(Approval).Digest)) {
		t.Fatal("raw payload in receipt")
	}
	_, err = first.Commit(10, 9, "ok", now, func([]Receipt) error { t.Fatal("double commit"); return nil })
	check(t, err, ErrInvalidFrame)
	// A new transport and a new service epoch are not a business change.
	a, b = sessions(t, Admin, false)
	check(t, a.WriteRequest(&buf, ToServer, request), nil)
	retry, err := b.ReadRequest(&buf, ToServer)
	check(t, err, nil)
	l, err = NewReplay(key, page)
	check(t, err, nil)
	attempt, got, err := l.Begin(retry, actor, 8, now.Add(24*time.Hour))
	check(t, err, nil)
	if attempt != nil || got == nil || *got != saved {
		t.Fatal("cached receipt not returned")
	}
	_, _, err = l.Begin(retry, denied, 8, now)
	check(t, err, ErrAccessDenied)
	for _, change := range []func(*Command, *Binding){
		func(c *Command, _ *Binding) { c.Request.IfRevision = new(uint64(8)) },
		func(c *Command, _ *Binding) { c.Body = Approval{NewID(), NewNonce()} },
		func(_ *Command, b *Binding) { b.Target = "different-target" },
		func(_ *Command, b *Binding) { b.Approver = "different-approval" },
	} {
		otherCmd, otherBinding := retry, actor
		change(&otherCmd, &otherBinding)
		_, _, err = l.Begin(otherCmd, otherBinding, 8, now)
		check(t, err, ErrOperationMismatch)
	}
	_, _, err = l.Begin(retry, actor, 8, now.Add(RetryWindow+time.Second))
	check(t, err, ErrExpired)
	retry.Request.OperationID = NewID()
	_, _, err = l.Begin(retry, actor, 7, now)
	check(t, err, ErrUnknown)
	retry.Request.OperationID, err = l.Issue(actor.Caller, now)
	check(t, err, nil)
	_, _, err = l.Begin(retry, actor, 7, now.Add(120*time.Second))
	check(t, err, ErrExpired)
	retry.Request.IfRevision = new(uint64(math.MaxUint64))
	_, _, err = l.Begin(retry, actor, math.MaxUint64, now)
	check(t, err, ErrRevisionExhausted)
	_, err = NewReplay(key, []Receipt{saved, saved})
	check(t, err, ErrInvalidFrame)

	t.Run("emergency-and-retention", func(t *testing.T) {
		emergency, _ := Lookup(Emergency, ToServer, "policy.revoke")
		deny := Command{Request: Request{Operation: emergency.Operation, OperationID: NewID(), IfRevision: new(uint64(1))}, Rule: emergency, Body: Empty{}}
		records := make([]Receipt, RecentReceipts)
		for i := range records {
			records[i] = saved
			records[i].OperationID = NewID()
		}
		records[0] = saved
		ledger, err := NewReplay(key, records)
		check(t, err, nil)
		attempt, _, err := ledger.Begin(deny, actor, 56, now)
		check(t, err, nil) // no prior ticket and revision already advanced
		_, err = attempt.Commit(57, 57, "ok", now, func(r []Receipt) error {
			if len(r) != RecentReceipts+1 || r[0] != saved {
				t.Fatal("premature receipt eviction")
			}
			return nil
		})
		check(t, err, nil)
		deny.Request.OperationID = NewID()
		later := now.Add(RetryWindow + time.Second)
		attempt, _, err = ledger.Begin(deny, actor, 57, later)
		check(t, err, nil)
		_, err = attempt.Commit(58, 58, "ok", later, func(r []Receipt) error {
			if len(r) != RecentReceipts {
				t.Fatalf("retained %d receipts", len(r))
			}
			return nil
		})
		check(t, err, nil)
		_, _, err = ledger.Begin(cmd, actor, 7, later)
		check(t, err, ErrUnknown)
	})
	t.Run("single-commit", func(t *testing.T) {
		ledger, err := NewReplay(key, nil)
		check(t, err, nil)
		op := cmd
		op.Request.OperationID, err = ledger.Issue(actor.Caller, now)
		check(t, err, nil)
		var wg sync.WaitGroup
		var publications atomic.Int32
		for range 16 {
			wg.Go(func() {
				a, cached, err := ledger.Begin(op, actor, 7, now)
				if err == ErrPending || cached != nil {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				_, err = a.Commit(9, 8, "ok", now, func([]Receipt) error { publications.Add(1); return nil })
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if publications.Load() != 1 {
			t.Fatal("duplicate execution")
		}
	})
	t.Run("capacity", func(t *testing.T) {
		page := make([]Receipt, maxReceipts)
		for i := range page {
			page[i] = saved
			page[i].OperationID = NewID()
		}
		page[0] = saved
		ledger, err := NewReplay(key, page[:ordinaryReceipts])
		check(t, err, nil)
		_, err = ledger.Issue(actor.Caller, now)
		check(t, err, ErrBusy)
		_, cached, err := ledger.Begin(cmd, actor, 8, now)
		check(t, err, nil)
		if cached == nil || *cached != saved {
			t.Fatal("lost cached result under pressure")
		}
		rule, _ := Lookup(Emergency, ToServer, "policy.revoke")
		deny := Command{Request: Request{Operation: rule.Operation, OperationID: NewID()}, Rule: rule, Body: Empty{}}
		a, _, err := ledger.Begin(deny, actor, 8, now)
		check(t, err, nil)
		_, err = a.Commit(10, 9, "ok", now, func(p []Receipt) error {
			if len(p) != ordinaryReceipts+1 || p[0] != saved {
				t.Fatal("evicted active safety receipt")
			}
			_, _, err := ledger.Begin(deny, actor, 8, now)
			check(t, err, ErrPending)
			return nil
		})
		check(t, err, nil)
		ledger, err = NewReplay(key, page)
		check(t, err, nil)
		_, _, err = ledger.Begin(deny, actor, 8, now)
		check(t, err, ErrBusy)
		_, err = ledger.Issue(actor.Caller, now.Add(25*time.Hour))
		check(t, err, nil)
		ledger, err = NewReplay(key, nil)
		check(t, err, nil)
		for range maxIssued {
			_, err = ledger.Issue(actor.Caller, now)
			check(t, err, nil)
		}
		_, err = ledger.Issue(actor.Caller, now)
		check(t, err, ErrBusy)
		_, err = ledger.Issue(actor.Caller, now.Add(2*time.Minute))
		check(t, err, nil)
		start, _ := Lookup(Control, ToServer, "pair.begin")
		q := Command{Request: Request{Operation: start.Operation}, Rule: start, Body: Empty{}}
		for range ordinaryPending {
			q.Request.OperationID = NewID()
			_, _, err = ledger.Begin(q, actor, 8, now)
			check(t, err, nil)
		}
		q.Request.OperationID = NewID()
		_, _, err = ledger.Begin(q, actor, 8, now)
		check(t, err, ErrBusy)
		_, _, err = ledger.Begin(deny, actor, 8, now)
		check(t, err, nil)
	})
	t.Run("uncertain-publication", func(t *testing.T) {
		op := cmd
		op.Request.OperationID, err = l.Issue(actor.Caller, now)
		check(t, err, nil)
		a, _, err := l.Begin(op, actor, 7, now)
		check(t, err, nil)
		failed := errors.New("readback failed")
		_, err = a.Commit(9, 8, "ok", now, func([]Receipt) error { return failed })
		check(t, err, failed)
		_, err = a.Commit(9, 8, "ok", now, func([]Receipt) error { t.Fatal("ambiguous publication retried"); return nil })
		check(t, err, ErrPending)
		_, _, err = l.Begin(op, actor, 7, now)
		check(t, err, ErrPending)
		a.Abort()
		_, _, err = l.Begin(op, actor, 7, now)
		check(t, err, ErrPending)
	})
}
