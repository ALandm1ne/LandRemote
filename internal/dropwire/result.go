package dropwire

import "landremote/internal/clipboardwire"

const (
	StateRejected = iota + 1
	StateCancelled
	StateAccepted
	StateExtracting
	StateCompleted
	StateFailed
	StatePartial
	StateFailedAfterAccept
	StateUnknown
)

const (
	ReasonNone = iota
	ReasonBusy
	ReasonUnsupported
	ReasonPermissionDenied
	ReasonStaleEpoch
	ReasonStaleGrant
	ReasonStaleGeometry
	ReasonUnknownFrame
	ReasonInvalidPoint
	ReasonTargetChanged
	ReasonUnsafeTarget
	ReasonSourceChanged
	ReasonLeaseExpired
	ReasonTimeout
	ReasonCancelledByUser
	ReasonAgentUnavailable
	ReasonAgentExit
	ReasonProtocolError
	ReasonDiskFailure
	ReasonInvalidMetadata
	ReasonExtractionFailure
	ReasonResultUnknown
	ReasonResourceLimit
	ReasonDesktopChanged
)

const (
	EvidenceEnteredOLE = 1 << iota
	EvidenceDescriptorExposed
	EvidenceStreamIssued
	EvidenceBytesProvided
	EvidenceAsyncStarted
	EvidenceDropAccepted
	EvidenceDiskPublishStarted
	EvidenceDiskPublished
	EvidenceFullContentCoverage
)

const (
	diskEvidence = EvidenceDiskPublishStarted | EvidenceDiskPublished
	oleEvidence  = EvidenceEnteredOLE | EvidenceDescriptorExposed | EvidenceStreamIssued |
		EvidenceBytesProvided | EvidenceAsyncStarted | EvidenceDropAccepted | EvidenceFullContentCoverage
)

type Result struct {
	State, Route    uint8
	Reason          uint16
	Effect, HRESULT uint32
	DeliveredFiles  uint32
	BytesProvided   uint64
	EvidenceFlags   uint32
}

func (r Result) Terminal() bool {
	return r.State != StateAccepted && r.State != StateExtracting
}

func (r Result) Validate() error {
	flags := r.EvidenceFlags
	if r.State < StateRejected || r.State > StateUnknown || r.Reason > ReasonDesktopChanged ||
		r.Effect > EffectCopy || r.DeliveredFiles > clipboardwire.MaxFileEntries ||
		flags & ^uint32(diskEvidence|oleEvidence) != 0 ||
		(r.BytesProvided != 0) != (flags&EvidenceBytesProvided != 0) {
		return ErrInvalidFrame
	}
	switch r.Route {
	case 0:
		if flags != 0 || r.Effect != 0 || r.DeliveredFiles != 0 ||
			(r.State != StateRejected && r.State != StateCancelled && r.State != StateFailed) {
			return ErrInvalidFrame
		}
	case RouteDirectory:
		if flags&oleEvidence != 0 || !r.Terminal() || r.State == StateFailedAfterAccept ||
			(r.DeliveredFiles != 0) != (flags&EvidenceDiskPublished != 0) ||
			(r.DeliveredFiles != 0 && flags&EvidenceDiskPublishStarted == 0) ||
			(r.DeliveredFiles == 0 && (r.State == StateCompleted || r.State == StatePartial)) ||
			(r.DeliveredFiles != 0 && r.State != StateCompleted && r.State != StatePartial && r.State != StateUnknown) {
			return ErrInvalidFrame
		}
	case RouteVirtualOLE:
		if flags&diskEvidence != 0 || r.State == StatePartial ||
			(flags != 0 && flags&EvidenceEnteredOLE == 0) ||
			((r.DeliveredFiles != 0 || r.BytesProvided != 0) && flags&EvidenceStreamIssued == 0) ||
			(r.State == StateCompleted && (r.DeliveredFiles == 0 || flags&EvidenceFullContentCoverage == 0)) ||
			((r.State == StateAccepted || r.State == StateCompleted || r.State == StateFailedAfterAccept) &&
				flags&EvidenceDropAccepted == 0) ||
			(r.State == StateAccepted && r.Effect != EffectCopy) {
			return ErrInvalidFrame
		}
	default:
		return ErrInvalidFrame
	}
	return nil
}

// ExtractDone carries the final outcome after an intermediate OLE result.
type ExtractDone Result

func (v ExtractDone) Validate() error {
	if v.Route != RouteVirtualOLE || (v.State != StateCompleted && v.State != StateFailedAfterAccept && v.State != StateUnknown) {
		return ErrInvalidFrame
	}
	return Result(v).Validate()
}
