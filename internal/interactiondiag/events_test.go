package interactiondiag

import (
	"reflect"
	"sync"
	"testing"
)

func TestFirstFailureAndBoundedHistory(t *testing.T) {
	r := New(3)
	e := Event{Operation: 9, Stage: StreamReadFailed, HRESULT: 0x80030102}
	seq := r.Fail(e)
	e.HRESULT = 0x80070490
	r.Fail(e)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range Capacity {
				r.Record(Event{Stage: StreamRangeComplete})
			}
		})
	}
	wg.Wait()
	s := r.Snapshot()
	if len(s.Events) != Capacity || len(s.FirstFailures) != 1 || s.FirstFailures[0].EventSequence != seq {
		t.Fatal("lost first failure")
	}
	for i, e := range s.Events {
		if e.Role != 3 || e.Instance == 0 || e.Trace == 0 || i > 0 && (e.EventSequence != s.Events[i-1].EventSequence+1 || e.TimeMonoUS < s.Events[i-1].TimeMonoUS) {
			t.Fatal(e)
		}
	}
	r.Finish(Event{Operation: 9, Stage: PublicationRetired, ParentSequence: seq})
	s = r.Snapshot()
	if len(s.FirstFailures) != 0 || len(s.Summaries) != 1 || s.Summaries[0].FirstFailure.HRESULT != 0x80030102 || s.Summaries[0].Terminal.ParentSequence != seq {
		t.Fatal("lost causal link")
	}
	for i := range SummaryCapacity + 1 {
		r.Finish(Event{Operation: uint64(i)})
	}
	if a := r.Snapshot().Summaries; len(a) != SummaryCapacity || a[0].Terminal.Operation != 1 {
		t.Fatal("summary ring")
	}
}

func TestOnlyNumericDiagnosticFields(t *testing.T) {
	typ := reflect.TypeFor[Event]()
	for i := range typ.NumField() {
		switch typ.Field(i).Type.Kind() {
		case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		default:
			t.Fatal(typ.Field(i))
		}
	}
}
