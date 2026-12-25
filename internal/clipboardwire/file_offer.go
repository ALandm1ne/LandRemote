package clipboardwire

import (
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	FileAttributeDirectory       = 0x10
	MaxFileBytes           int64 = 1 << 40 // Sum of the declared file sizes in one copy.

	// FILEDESCRIPTORW reserves one of 260 UTF-16 units for the terminator.
	// Each unit needs at most three bytes when converted to UTF-8.
	maxFileNameBytes  = 259 * 3
	offerPrefix       = 11 // Format, TextLen, PNGLen, entry count
	entryPrefix       = 23 // Size, Attributes, LastWriteTime, fingerprint flag, name length
	maxFileOfferBytes = offerPrefix + MaxFileEntries*(entryPrefix+sha256.Size+maxFileNameBytes)
	offerChunkPrefix  = 8 + sha256.Size // total bytes, byte offset, metadata hash
)

// FileDescriptorEntry carries only metadata. Name is a relative UTF-8 path
// separated by '/'. LastWriteTime is a Win32 FILETIME in 100ns ticks. Zero
// means absent for both the timestamp and the optional preexisting SHA-256.
// Do not read a file on copy to populate Fingerprint.
type FileDescriptorEntry struct {
	Name          string
	Size          int64
	Attributes    uint32
	LastWriteTime uint64
	Fingerprint   [32]byte
}

func reservedFileComponent(part string) bool {
	stem, _, _ := strings.Cut(part, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
		return true
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		r, size := utf8.DecodeRuneInString(stem[3:])
		return size == len(stem)-3 && strings.ContainsRune("123456789¹²³", r)
	}
	return false
}

// Apply the same Windows rules on every OS. Do not clean hostile paths into
// valid ones or allow an alternate separator, drive prefix or data stream.
func validFilePath(name string) bool {
	if len(name) == 0 || len(name) > maxFileNameBytes || !utf8.ValidString(name) ||
		strings.ContainsAny(name, "\\:*?\"<>|") {
		return false
	}
	units := 0
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || reservedFileComponent(part) {
			return false
		}
		n := 0
		for _, r := range part {
			if unicode.IsControl(r) {
				return false
			}
			n += utf16.RuneLen(r)
		}
		units += n + 1 // separator or final NUL
		if n > 255 || units > 260 {
			return false
		}
	}
	return true
}

// ValidateFileDescriptors preserves the index order used by FileContents.
// Check ancestors in a second pass so a late file cannot replace a directory.
func ValidateFileDescriptors(entries []FileDescriptorEntry) error {
	if len(entries) == 0 || len(entries) > MaxFileEntries {
		return invalid
	}
	directories := make(map[string]bool, len(entries))
	var total int64
	for _, e := range entries {
		if !validFilePath(e.Name) || e.Size < 0 || e.Size > MaxFileBytes-total || e.LastWriteTime >= 1<<63 {
			return invalid
		}
		total += e.Size
		// Only readonly, hidden, system, directory and archive can combine.
		// FILE_ATTRIBUTE_NORMAL is standalone. Never admit reparse points.
		const combinable = 1 | 2 | 4 | FileAttributeDirectory | 0x20
		if e.Attributes != 0x80 && e.Attributes&^combinable != 0 {
			return invalid
		}
		dir := e.Attributes&FileAttributeDirectory != 0
		if dir && (e.Size != 0 || e.Fingerprint != [32]byte{}) {
			return invalid
		}
		key := strings.ToUpper(e.Name)
		if _, exists := directories[key]; exists {
			return invalid
		}
		directories[key] = dir
	}
	for path := range directories {
		for i, r := range path {
			if r == '/' {
				if dir, exists := directories[path[:i]]; exists && !dir {
					return invalid
				}
			}
		}
	}
	return nil
}

// FileOffer optionally advertises text and PNG alternatives under the same
// Ref. Fetch those representations using ordinary v2 OpRequest messages.
type FileOffer struct {
	OfferID         Ref
	Entries         []FileDescriptorEntry
	Format          Format
	TextLen, PNGLen uint32
}

func (o FileOffer) Validate() error {
	if !isValidFileRef(o.OfferID) {
		return invalid
	}
	if o.Format != 0 || o.TextLen != 0 || o.PNGLen != 0 {
		m := Message{Ref: o.OfferID, Opcode: OpOffer, Format: o.Format, TextLen: o.TextLen, PNGLen: o.PNGLen}
		if err := m.Validate(); err != nil {
			return err
		}
	}
	return ValidateFileDescriptors(o.Entries)
}

// EncodeFileOffer emits only metadata. All integers are big endian. Each
// frame repeats the total, offset and SHA-256 of the complete metadata so
// even a group split inside a UTF-8 name can be checked before publication.
func EncodeFileOffer(o FileOffer) ([][]byte, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	be := binary.BigEndian
	data := be.AppendUint32([]byte{byte(o.Format)}, o.TextLen)
	data = be.AppendUint32(data, o.PNGLen)
	data = be.AppendUint16(data, uint16(len(o.Entries)))
	for _, e := range o.Entries {
		data = be.AppendUint64(data, uint64(e.Size))
		data = be.AppendUint32(data, e.Attributes)
		data = be.AppendUint64(data, e.LastWriteTime)
		present := e.Fingerprint != [32]byte{}
		if present {
			data = append(data, 1)
		} else {
			data = append(data, 0)
		}
		data = be.AppendUint16(data, uint16(len(e.Name)))
		if present {
			data = append(data, e.Fingerprint[:]...)
		}
		data = append(data, e.Name...)
	}
	sum := sha256.Sum256(data)
	var frames [][]byte
	for offset := 0; offset < len(data); offset += MaxChunkPayload {
		end := min(offset+MaxChunkPayload, len(data))
		b := make([]byte, 0, HeaderSize+offerChunkPrefix+end-offset)
		b = appendFileHeader(b, OpFileOffer, o.OfferID, 0)
		b = be.AppendUint32(b, uint32(len(data)))
		b = be.AppendUint32(b, uint32(offset))
		b = append(b, sum[:]...)
		frames = append(frames, append(b, data[offset:end]...))
	}
	return frames, nil
}

func decodeFileOffer(id Ref, data []byte) (*FileOffer, error) {
	if len(data) < offerPrefix {
		return nil, invalid
	}
	be := binary.BigEndian
	count := int(be.Uint16(data[9:]))
	if count == 0 || count > MaxFileEntries || len(data) < offerPrefix+count*(entryPrefix+1) {
		return nil, invalid
	}
	o := FileOffer{
		OfferID: id, Format: Format(data[0]), TextLen: be.Uint32(data[1:]), PNGLen: be.Uint32(data[5:]),
		Entries: make([]FileDescriptorEntry, count),
	}
	data = data[offerPrefix:]
	for i := range o.Entries {
		if len(data) < entryPrefix || data[20] > 1 {
			return nil, invalid
		}
		e := &o.Entries[i]
		e.Size = int64(be.Uint64(data))
		e.Attributes = be.Uint32(data[8:])
		e.LastWriteTime = be.Uint64(data[12:])
		present := data[20] == 1
		n := int(be.Uint16(data[21:]))
		data = data[entryPrefix:]
		if present {
			if len(data) < sha256.Size {
				return nil, invalid
			}
			e.Fingerprint = [32]byte(data[:sha256.Size])
			if e.Fingerprint == [32]byte{} {
				return nil, invalid
			}
			data = data[sha256.Size:]
		}
		if n == 0 || n > maxFileNameBytes || n > len(data) {
			return nil, invalid
		}
		e.Name = string(data[:n])
		data = data[n:]
	}
	if len(data) != 0 || o.Validate() != nil {
		return nil, invalid
	}
	return &o, nil
}

// FileOfferAssembler accepts one ordered descriptor group at a time. Call
// Reset on a desktop or clipboard change. Serialize Push and Reset.
type FileOfferAssembler struct {
	id   Ref
	sum  [32]byte
	data []byte
}

func (a *FileOfferAssembler) Reset() { *a = FileOfferAssembler{} }

// StartsFileOffer lets the ordered receiver capture the clipboard sequence
// once and abandon any incomplete metadata left by a superseded copy.
func StartsFileOffer(b []byte) bool {
	op, _, req, p, err := parseFileHeader(b)
	return err == nil && op == OpFileOffer && req == 0 && len(p) > offerChunkPrefix && binary.BigEndian.Uint32(p[4:]) == 0
}

// Push copies frame data and returns nil until the entire group is valid.
func (a *FileOfferAssembler) Push(b []byte) (offer *FileOffer, err error) {
	defer func() {
		if err != nil || offer != nil {
			a.Reset()
		}
	}()
	op, id, requestID, p, err := parseFileHeader(b)
	if err != nil || op != OpFileOffer || requestID != 0 || len(p) <= offerChunkPrefix {
		return nil, invalid
	}
	total, offset := binary.BigEndian.Uint32(p), binary.BigEndian.Uint32(p[4:])
	sum := [32]byte(p[8:offerChunkPrefix])
	p = p[offerChunkPrefix:]
	if total > maxFileOfferBytes || offset >= total || offset != uint32(len(a.data)) ||
		len(p) != min(MaxChunkPayload, int(total-offset)) {
		return nil, invalid
	}
	if a.data == nil {
		a.id, a.sum, a.data = id, sum, make([]byte, 0, total)
	}
	if id != a.id || sum != a.sum || int(total) != cap(a.data) {
		return nil, invalid
	}
	a.data = append(a.data, p...)
	if len(a.data) < int(total) {
		return nil, nil
	}
	if sha256.Sum256(a.data) != sum {
		return nil, invalid
	}
	return decodeFileOffer(id, a.data)
}
