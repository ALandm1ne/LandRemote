package clipboardwire

import "encoding/binary"

// One request grants credit for one bounded range. Every response, chunk and
// cancellation repeats the entire request so a reused stream or stale grant
// cannot redirect bytes to another file, seek position or clipboard copy.
const MaxFileRangeBytes = 256 << 10

type FileFrame interface {
	Request() FileContentPullReq
	Validate() error
}

// FileContentPullReq addresses exactly Length bytes. The reader clamps reads
// at EOF locally, so neither zero-length nor short responses are valid.
type FileContentPullReq struct {
	OfferID   Ref
	FileIndex uint32
	Offset    int64
	Length    uint32
	RequestID uint64
}

func (r FileContentPullReq) Request() FileContentPullReq { return r }

func (r FileContentPullReq) Validate() error {
	if !isValidFileRef(r.OfferID) ||
		r.RequestID == 0 || r.FileIndex >= MaxFileEntries || r.Offset < 0 ||
		r.Length == 0 || r.Length > MaxFileRangeBytes || r.Offset > MaxFileBytes-int64(r.Length) {
		return invalid
	}
	return nil
}

// ValidateFor binds the request to a previously validated, immutable offer.
func (r FileContentPullReq) ValidateFor(o FileOffer) error {
	if r.Validate() != nil || r.OfferID != o.OfferID || len(o.Entries) > MaxFileEntries || int(r.FileIndex) >= len(o.Entries) {
		return invalid
	}
	f := o.Entries[r.FileIndex]
	if f.Attributes&FileAttributeDirectory != 0 || f.Size > MaxFileBytes || r.Offset+int64(r.Length) > f.Size {
		return invalid
	}
	return nil
}

// SHA256 covers just this range, even when the whole file has a fingerprint.
type FileContentPullResp struct {
	FileContentPullReq
	SHA256 [32]byte
}

type FileContentPullChunk struct {
	FileContentPullReq
	Position uint32 // relative to the requested Offset
	Data     []byte
}

// Fixed strides bound the frame count as well as the number of bytes.
func (c FileContentPullChunk) Validate() error {
	if c.FileContentPullReq.Validate() != nil || c.Position >= c.Length || c.Position%MaxChunkPayload != 0 ||
		len(c.Data) != int(min(MaxChunkPayload, c.Length-c.Position)) {
		return invalid
	}
	return nil
}

type FileContentPullCancel struct {
	FileContentPullReq
	Code Code
}

func (c FileContentPullCancel) Validate() error {
	if c.Code < CodeStale || c.Code > CodeBusy {
		return invalid
	}
	return c.FileContentPullReq.Validate()
}

// The common big-endian suffix after the v2 header is index (4), absolute
// offset (8), length (4). Only a chunk can carry file contents.
const fileRangeSize = 16

// EncodeFileFrame takes one of the four file frame values.
func EncodeFileFrame(m FileFrame) ([]byte, error) {
	var op Opcode
	n := HeaderSize + fileRangeSize
	switch v := m.(type) {
	case FileContentPullReq:
		op = OpFilePull
	case FileContentPullResp:
		op = OpFileResp
		n += len(v.SHA256)
	case FileContentPullChunk:
		op = OpFileChunk
		n += 4 + len(v.Data)
	case FileContentPullCancel:
		op = OpFileCancel
		n++
	default:
		return nil, invalid
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	r := m.Request()
	b := appendFileHeader(make([]byte, 0, n), op, r.OfferID, r.RequestID)
	be := binary.BigEndian
	b = be.AppendUint32(b, r.FileIndex)
	b = be.AppendUint64(b, uint64(r.Offset))
	b = be.AppendUint32(b, r.Length)
	switch v := m.(type) {
	case FileContentPullResp:
		b = append(b, v.SHA256[:]...)
	case FileContentPullChunk:
		b = be.AppendUint32(b, v.Position)
		b = append(b, v.Data...)
	case FileContentPullCancel:
		b = append(b, byte(v.Code))
	}
	return b, nil
}

// DecodeFileFrame borrows FileContentPullChunk.Data from b until consumed.
func DecodeFileFrame(b []byte) (FileFrame, error) {
	op, id, requestID, p, err := parseFileHeader(b)
	if err != nil || len(p) < fileRangeSize {
		return nil, invalid
	}
	be := binary.BigEndian
	r := FileContentPullReq{
		OfferID: id, RequestID: requestID, FileIndex: be.Uint32(p),
		Offset: int64(be.Uint64(p[4:])), Length: be.Uint32(p[12:]),
	}
	p = p[fileRangeSize:]
	var m FileFrame
	switch {
	case op == OpFilePull && len(p) == 0:
		m = r
	case op == OpFileResp && len(p) == 32:
		m = FileContentPullResp{r, [32]byte(p)}
	case op == OpFileChunk && len(p) > 4:
		m = FileContentPullChunk{r, be.Uint32(p), p[4:len(p):len(p)]}
	case op == OpFileCancel && len(p) == 1:
		m = FileContentPullCancel{r, Code(p[0])}
	default:
		return nil, invalid
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}
