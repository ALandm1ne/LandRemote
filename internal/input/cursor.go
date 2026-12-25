package input

// Cursor ownership applies to one capture generation, never to an input position.
type CursorOwner byte

const (
	CursorInVideo CursorOwner = 1 + iota
	CursorSeparate
)

type CursorKind byte

const (
	CursorHidden CursorKind = iota
	CursorSystem
	CursorRGBA
)

// System IDs are portable ordinals, not Win32 resource identifiers.
const (
	Arrow byte = 1 + iota
	IBeam
	Wait
	Cross
	UpArrow
	SizeNWSE
	SizeNESW
	SizeWE
	SizeNS
	SizeAll
	No
	Hand
	AppStarting
	Help
	Pin
	Person
)
const CursorLimit = 128

// RGBA is straight-alpha, top-down, tightly packed. Published shapes are immutable.
type CursorShape struct {
	Kind                      CursorKind
	System                    byte
	Width, Height, HotX, HotY uint16
	RGBA                      []byte
}

func (s CursorShape) Valid() bool {
	if s.Kind == CursorRGBA {
		return s.System == 0 && s.Width > 0 && s.Width <= CursorLimit && s.Height > 0 && s.Height <= CursorLimit && s.HotX < s.Width && s.HotY < s.Height && len(s.RGBA) == int(s.Width)*int(s.Height)*4
	}
	return s.Width|s.Height|s.HotX|s.HotY == 0 && len(s.RGBA) == 0 && (s.Kind == CursorHidden && s.System == 0 || s.Kind == CursorSystem && s.System >= Arrow && s.System <= Person)
}

type CursorSource interface{ Sample() *CursorShape } // nil: sample failed; retain last valid state

type CursorView struct {
	Epoch, Seq uint64
	Owner      CursorOwner
	Shape      *CursorShape
}

// Ordered control records can lead or lag presentation. Keep the displayed
// generation plus a bounded lookahead for rapid capture changes.
type CursorTimeline struct {
	current CursorView
	pending [4]CursorView
	floor   uint64
}

func (t *CursorTimeline) slot(e uint64) *CursorView {
	if e <= t.floor || e < t.current.Epoch {
		return nil
	}
	if e == t.current.Epoch {
		return &t.current
	}
	oldest := &t.pending[0]
	for i := range t.pending {
		p := &t.pending[i]
		if p.Epoch == e {
			return p
		}
		if p.Epoch < oldest.Epoch {
			oldest = p
		}
	}
	if oldest.Epoch > e {
		return nil
	}
	*oldest = CursorView{Epoch: e}
	return oldest
}
func (t *CursorTimeline) Policy(e uint64, o CursorOwner) {
	if v := t.slot(e); v != nil && v.Owner == 0 {
		v.Owner = o
	}
}
func (t *CursorTimeline) State(e, seq uint64, s *CursorShape) {
	if v := t.slot(e); v != nil && seq > v.Seq {
		v.Seq = seq
		v.Shape = s
	}
}
func (t *CursorTimeline) Present(e uint64) {
	if e <= t.floor || e <= t.current.Epoch {
		return
	}
	t.current = CursorView{Epoch: e}
	for i, p := range t.pending {
		if p.Epoch == e {
			t.current = p
		}
		if p.Epoch <= e {
			t.pending[i] = CursorView{}
		}
	}
}
func (t *CursorTimeline) View() CursorView {
	if t.current.Owner == 0 {
		return CursorView{}
	}
	return t.current
}
func (t *CursorTimeline) ClearThrough(e uint64) {
	t.floor = max(t.floor, e)
	if t.current.Epoch <= e {
		t.current = CursorView{}
	}
	for i, p := range t.pending {
		if p.Epoch <= e {
			t.pending[i] = CursorView{}
		}
	}
}
func (t *CursorTimeline) Reset() {
	e := t.current.Epoch
	for _, p := range t.pending {
		e = max(e, p.Epoch)
	}
	t.ClearThrough(e)
}
