package viewerwire

import (
	"errors"

	"landremote/internal/media"
)

// PresentReceipt is the native viewer's Present2 record. The client matches
// it to its own presentation history before granting any authority.
type PresentReceipt struct {
	Shown      bool   `json:"shown"`
	Active     bool   `json:"active"`
	Tagged     bool   `json:"tagged"`
	Width      uint32 `json:"width"`
	Height     uint32 `json:"height"`
	Seq        uint64 `json:"seq,string"`
	CaptureNS  int64  `json:"captureNs,string"`
	ReceivedNS int64  `json:"receivedNs,string"`
	Epoch      uint64 `json:"epoch,string"`
	ConfigID   uint32 `json:"configId"`
}

func (r PresentReceipt) Identity() media.AUIdentity {
	return media.AUIdentity{Epoch: r.Epoch, ConfigID: r.ConfigID, Seq: r.Seq}
}

func DecodePresentReceipt(raw []byte) (PresentReceipt, error) {
	var r PresentReceipt
	if err := decodeRecord(raw, &r, 10); err != nil {
		return PresentReceipt{}, err
	}
	if !r.Identity().Valid() || r.Shown && (r.Width == 0 || r.Height == 0) || !r.Shown && r.Active {
		return PresentReceipt{}, errors.New("viewerwire: invalid presentation receipt")
	}
	return r, nil
}
