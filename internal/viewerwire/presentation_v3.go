package viewerwire

import (
	"bytes"
	"encoding/json/v2"
	"errors"
)

type PresentationID struct {
	PresentID        uint64 `json:"presentId,string"`
	SourceRevision   uint64 `json:"sourceRevision,string"`
	DisplayRevision  uint64 `json:"displayRevision,string"`
	GeometryRevision uint64 `json:"geometryRevision,string"`
	WindowGeneration uint64 `json:"windowGeneration,string"`
	VisibilityEpoch  uint64 `json:"visibilityEpoch,string"`
	FocusGeneration  uint64 `json:"focusGeneration,string"`
	AUSeq            uint64 `json:"auSeq,string"`
}

func (p PresentationID) Valid() bool {
	return p.PresentID != 0 && p.SourceRevision != 0 && p.DisplayRevision != 0 && p.GeometryRevision != 0 && p.WindowGeneration != 0 && p.VisibilityEpoch != 0 && p.FocusGeneration != 0 && p.AUSeq != 0
}

type Present3 struct {
	PresentReceipt
	PresentationID
}

var errMobileRecord = errors.New("viewerwire: invalid mobile record")

// These records contain only canonical ASCII names, decimal strings and scalars.
func mobileRecord(raw []byte, dst any, count, limit int) bool {
	return len(raw) <= limit && !bytes.ContainsRune(raw, '\\') && decodeRecord(raw, dst, count) == nil
}

func DecodePresent3(raw []byte) (Present3, error) {
	var v Present3
	if !mobileRecord(raw, &v, 18, 1024) || !v.PresentationID.Valid() || !v.Identity().Valid() || v.AUSeq != v.Seq || v.Active && !v.Shown ||
		v.Width == 0 || v.Width > 16384 || v.Height == 0 || v.Height > 16384 {
		return Present3{}, errMobileRecord
	}
	return v, nil
}

func encodeMobile[T any](v T, decode func([]byte) (T, error)) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if _, err = decode(b); err != nil {
		return nil, err
	}
	return b, nil
}
func EncodePresent3(v Present3) ([]byte, error) { return encodeMobile(v, DecodePresent3) }
