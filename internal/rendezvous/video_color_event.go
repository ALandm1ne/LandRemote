package rendezvous

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"strings"
	"time"
	"unicode"
)

const (
	VideoColorEventsV1 uint8  = 1
	VideoSyncAttempt   uint32 = 0x53594E43 // "SYNC", a signed Hello, never an Offer.

	VideoResumeKeep     = "keep"
	VideoResumeBaseline = "baseline"
	VideoResumeClose    = "close"

	maxVideoColorEvent = 1024
)

var (
	errVideoColorCapability = errors.New("video: invalid color event capability")
	errVideoColorEvent      = errors.New("video: invalid color event")
)

// The field is on the embedded payloads. Giving either of them UnmarshalJSON
// would also intercept the enclosing Hello/Ready and discard its other fields.
// Check the authenticated wire spelling before older decoders can fold names.
func checkVideoColorCapability(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil {
		return errVideoColorCapability
	}
	for k, v := range fields {
		const name = "video_color_events"
		if strings.EqualFold(k, name) && (k != name || string(v) != "0" && string(v) != "1") {
			return errVideoColorCapability
		}
	}
	return nil
}

// VideoColorEventsEnabled checks a signed Hello/Ready exchange. Old hosts can
// ignore the offer when selecting SDR. HDR requires an explicit agreement.
func VideoColorEventsEnabled(hello VideoHelloPayload, ready VideoReadyPayload) (bool, error) {
	if hello.VideoColorEvents > VideoColorEventsV1 || ready.VideoColorEvents > hello.VideoColorEvents {
		return false, errVideoColorCapability
	}
	enabled := ready.VideoColorEvents == VideoColorEventsV1
	r := ready.VideoV2
	if r == nil || !enabled && r.Format.ColorSpace != ColorSpaceHDR10 {
		return enabled, nil
	}
	if !enabled || !hello.Video || hello.VideoV2 == nil {
		return false, errVideoColorCapability
	}
	if !validColorSelection(r.SelectionID, r.Digest) || r.Digest != r.Format.Digest() {
		return false, errVideoColorEvent
	}
	if err := ValidateVideoSelection(*hello.VideoV2, r.Format, ready.ControlMode != ""); err != nil {
		return false, err
	}
	return true, nil
}

type VideoFormatLostPayload struct {
	SelectionID string `json:"selection_id"`
	Digest      string `json:"digest"`
	Reason      string `json:"reason"`
}

type VideoResumePayload struct {
	RequestNonce string `json:"request_nonce"`
	HighWater    uint64 `json:"high_water"`
	SelectionID  string `json:"selection_id"`
	Digest       string `json:"digest"`
	Action       string `json:"action"`
}

// Each event is a closed record. JSON v2 rejects duplicate names, malformed
// Unicode and case variants. Check for missing/null fields as well, since a
// zero high_water is meaningful before the first Offer has been consumed.
func decodeVideoColorEvent(raw []byte, dst any, count int) error {
	var fields map[string]jsontext.Value
	if len(raw) > maxVideoColorEvent || json.Unmarshal(raw, &fields) != nil || len(fields) != count {
		return errVideoColorEvent
	}
	for _, v := range fields {
		if v.Kind() == 'n' {
			return errVideoColorEvent
		}
	}
	if json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)) != nil {
		return errVideoColorEvent
	}
	return nil
}

func validColorSelection(id, digest string) bool {
	if strings.TrimSpace(id) == "" || strings.IndexFunc(id, unicode.IsControl) >= 0 ||
		len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (p *VideoFormatLostPayload) UnmarshalJSON(raw []byte) error {
	type wire VideoFormatLostPayload
	var v wire
	if decodeVideoColorEvent(raw, &v, 3) != nil || !validColorSelection(v.SelectionID, v.Digest) {
		return errVideoColorEvent
	}
	switch v.Reason {
	case "source_hdr_disabled", "source_hdr_requires_420", "capture_precision_lost",
		"capture_target_changed", "desktop_changed", "encoder_surface_lost",
		"encoder_color_mismatch", "encoder_budget_exceeded", "display_topology_changed", "device_removed":
		*p = VideoFormatLostPayload(v)
		return nil
	}
	return errVideoColorEvent
}

func (p *VideoResumePayload) UnmarshalJSON(raw []byte) error {
	type wire VideoResumePayload
	var v wire
	if decodeVideoColorEvent(raw, &v, 5) != nil || !validColorSelection(v.SelectionID, v.Digest) ||
		len(v.RequestNonce) < 16 || strings.TrimSpace(v.RequestNonce) != v.RequestNonce ||
		strings.IndexFunc(v.RequestNonce, unicode.IsControl) >= 0 {
		return errVideoColorEvent
	}
	switch v.Action {
	case VideoResumeKeep, VideoResumeBaseline, VideoResumeClose:
		*p = VideoResumePayload(v)
		return nil
	}
	return errVideoColorEvent
}

// NextEpoch uses an authenticated high-water mark, including Offers that
// failed after AcceptOffer. Control reserves the low 32 input epoch bits.
func (p VideoResumePayload) NextEpoch(highestOffered, committed uint64, control bool) (uint64, error) {
	if p.Action != VideoResumeKeep && p.Action != VideoResumeBaseline {
		return 0, ErrSessionClosed
	}
	last := max(highestOffered, committed, p.HighWater)
	if last == math.MaxUint64 || control && last >= math.MaxUint32 {
		return 0, ErrStaleEpoch
	}
	return last + 1, nil
}

// VideoColorBinding pins the original authenticated Hello payload bytes and
// current Ready. The caller owns pairing/authorization and serializes selection
// changes with event handling. Use the session guard once, in these methods.
// Re-signed notifications have fresh nonces. Coalesce transitions by the
// retired (session, epoch, selection), independently of envelope replay.
type VideoColorBinding struct {
	HostPublic       ed25519.PublicKey
	ControllerPublic ed25519.PublicKey
	SessionID        string
	Epoch            uint64
	OriginalHello    []byte
	Ready            VideoReadyPayload
	Guard            *ReplayGuard
}

func (b VideoColorBinding) verify(env Envelope, kind string, now time.Time) error {
	if b.Guard == nil || len(b.ControllerPublic) != ed25519.PublicKeySize || len(b.HostPublic) != ed25519.PublicKeySize ||
		env.Kind != kind || env.SessionID != b.SessionID || b.Epoch == 0 {
		return errVideoColorEvent
	}
	if b.Ready.ControlMode != "" && max(env.Epoch, b.Epoch) > math.MaxUint32 {
		return ErrStaleEpoch
	}
	from, to := b.HostPublic, b.ControllerPublic
	if kind == KindHello {
		from, to = to, from
		if env.Attempt != VideoSyncAttempt || env.Epoch <= b.Epoch || !bytes.Equal(env.Payload, b.OriginalHello) {
			return errVideoColorEvent
		}
	} else if len(env.Payload) > maxVideoColorEvent {
		return errVideoColorEvent
	}
	return VerifyEnvelope(env, from, DeviceIDFromPublic(from), DeviceIDFromPublic(to), now)
}

func (b VideoColorBinding) checkSelection() error {
	var hello VideoHello
	if b.Ready.VideoV2 == nil || DecodeVideoLeg(b.OriginalHello, &hello) != nil {
		return errVideoColorCapability
	}
	if enabled, err := VideoColorEventsEnabled(hello.VideoHelloPayload, b.Ready); err != nil || !enabled {
		return errVideoColorCapability
	}
	return nil
}

func (b VideoColorBinding) accept(env Envelope, selectionID, digest string, now time.Time) error {
	if err := b.checkSelection(); err != nil {
		return err
	}
	r := b.Ready.VideoV2
	if r.SelectionID != selectionID || r.Digest != digest {
		return errVideoColorEvent
	}
	return b.Guard.checkNonce(env.From, env.SessionID, env.Nonce, now, true)
}

// VerifySync authenticates an unchanged Hello at the host. The proposed
// epoch may already have been consumed, so this never calls AcceptOffer.
func (b VideoColorBinding) VerifySync(request Envelope, now time.Time) error {
	if err := b.verify(request, KindHello, now); err != nil {
		return err
	}
	if err := b.checkSelection(); err != nil {
		return err
	}
	return b.Guard.checkNonce(request.From, request.SessionID, request.Nonce, now, true)
}

// VerifyFormatLost authenticates a host notification for the current epoch.
func (b VideoColorBinding) VerifyFormatLost(env Envelope, now time.Time) (VideoFormatLostPayload, error) {
	var p VideoFormatLostPayload
	if env.Epoch != b.Epoch {
		return p, ErrStaleEpoch
	}
	if err := b.verify(env, KindVideoFormatLost, now); err != nil {
		return p, err
	}
	if err := p.UnmarshalJSON(env.Payload); err != nil {
		return p, err
	}
	if err := b.accept(env, p.SelectionID, p.Digest, now); err != nil {
		return VideoFormatLostPayload{}, err
	}
	return p, nil
}

// VerifyResume binds the host reply to the controller's outstanding signed
// Hello. The proposed epoch can be below the authenticated host high-water.
func (b VideoColorBinding) VerifyResume(request, env Envelope, now time.Time) (VideoResumePayload, error) {
	var p VideoResumePayload
	if env.Epoch != request.Epoch {
		return p, ErrStaleEpoch
	}
	if err := b.verify(request, KindHello, now); err != nil {
		return p, err
	}
	if err := b.verify(env, KindVideoResume, now); err != nil {
		return p, err
	}
	if p.UnmarshalJSON(env.Payload) != nil || p.RequestNonce != request.Nonce {
		return VideoResumePayload{}, errVideoColorEvent
	}
	if b.Ready.ControlMode != "" && p.HighWater > math.MaxUint32 {
		return VideoResumePayload{}, ErrStaleEpoch
	}
	if err := b.accept(env, p.SelectionID, p.Digest, now); err != nil {
		return VideoResumePayload{}, err
	}
	return p, nil
}
