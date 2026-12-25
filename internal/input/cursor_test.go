package input

import "testing"

func TestCursorEpochHandoff(t *testing.T) {
	var c CursorTimeline
	arrow := &CursorShape{Kind: CursorSystem, System: Arrow}
	hand := &CursorShape{Kind: CursorSystem, System: Hand}
	c.Policy(5, CursorSeparate)
	c.State(5, 1, arrow)
	if c.View().Owner != 0 {
		t.Fatal("policy is not a presentation receipt")
	}
	c.Present(5)
	if c.View() != (CursorView{5, 1, CursorSeparate, arrow}) {
		t.Fatal(c.View())
	}
	c.Policy(6, CursorInVideo)
	c.State(5, 3, hand)
	c.State(5, 2, arrow)
	if c.View().Shape != hand {
		t.Fatal("stale seq or future policy displaced visible shape")
	}
	c.Present(6)
	if v := c.View(); v.Owner != CursorInVideo || v.Shape != nil {
		t.Fatal(v)
	}
	c.Present(7)
	if c.View().Owner != 0 {
		t.Fatal("reused old owner before policy")
	}
	c.Policy(6, CursorSeparate)
	c.State(6, 100, arrow)
	c.Present(5)
	c.State(7, 1, hand)
	c.Policy(7, CursorSeparate)
	if c.View().Shape != hand || c.View().Epoch != 7 {
		t.Fatal(c.View())
	}
	c.Policy(7, CursorInVideo)
	if c.View().Owner != CursorSeparate {
		t.Fatal("ownership changed within epoch")
	}
	c.ClearThrough(6)
	if c.View().Epoch != 7 {
		t.Fatal("stale revoke")
	}
	c.Policy(8, CursorSeparate)
	c.Reset()
	c.Policy(8, CursorSeparate)
	c.Present(8)
	if c.View().Owner != 0 {
		t.Fatal("resurrected old epoch")
	}
	c.Present(9)
	c.Policy(9, CursorInVideo)
	if c.View().Owner != CursorInVideo {
		t.Fatal("fresh snapshot refused")
	}
}

func TestQueuedCursorPolicies(t *testing.T) {
	var c CursorTimeline
	c.Policy(3, CursorInVideo)
	c.Policy(4, CursorSeparate)
	c.Present(3)
	if c.View().Owner != CursorInVideo {
		t.Fatal("first frame lost its pending policy")
	}
	c.Present(4)
	if c.View().Owner != CursorSeparate {
		t.Fatal("next frame lost its pending policy")
	}
}
