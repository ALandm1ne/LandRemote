// A corpus is a byte-for-byte snapshot of pattern Source output, not an RTP dump.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"

	"landremote/internal/winmedia"
)

const (
	magic    = "LRPAT01\n"
	maxCount = 300
	maxBytes = 32 << 20 // whole file, including metadata
)

func validCount(n int) bool { return n >= 1 && n <= maxCount }

func capture(ctx context.Context, n int, log winmedia.LogFunc) ([]byte, error) {
	if !validCount(n) {
		return nil, fmt.Errorf("AU count must be 1..%d", maxCount)
	}
	b := binary.LittleEndian.AppendUint32([]byte(magic), uint32(n))
	full := errors.New("collected requested AUs")
	count := 0
	err := winmedia.Source(ctx, "pattern", new(atomic.Bool), func(s winmedia.Sample) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(s.Data) == 0 || len(s.Data) > winmedia.MaxAU || len(b)+8+len(s.Data) > maxBytes {
			return errors.New("pattern output outside corpus size limits")
		}
		if count == 0 && !winmedia.Keyframe(s.Data) {
			return errors.New("first pattern AU is not an IDR")
		}
		b = binary.LittleEndian.AppendUint32(b, s.Stamp)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(s.Data)))
		b = append(b, s.Data...)
		count++
		if count == n {
			return full
		}
		return nil
	}, log)
	if err != full {
		return nil, fmt.Errorf("source ended after %d/%d AUs: %w", count, n, errors.Join(errIncomplete, err))
	}
	return b, ctx.Err()
}

func parse(b []byte) ([]winmedia.Sample, error) {
	if len(b) < len(magic)+4 || len(b) > maxBytes || !bytes.HasPrefix(b, []byte(magic)) {
		return nil, errors.New("invalid pattern corpus header or size")
	}
	b = b[len(magic):]
	count := int(binary.LittleEndian.Uint32(b))
	b = b[4:]
	if !validCount(count) {
		return nil, errors.New("invalid corpus AU count")
	}
	samples := make([]winmedia.Sample, 0, count)
	for i := 0; i < count; i++ {
		if len(b) < 8 {
			return nil, fmt.Errorf("AU %d: truncated header", i)
		}
		stamp, size := binary.LittleEndian.Uint32(b), binary.LittleEndian.Uint32(b[4:])
		b = b[8:]
		if size == 0 || size > winmedia.MaxAU || size > uint32(len(b)) {
			return nil, fmt.Errorf("AU %d: invalid size %d", i, size)
		}
		data := b[:size:size]
		b = b[size:]
		if i == 0 && !winmedia.Keyframe(data) {
			return nil, errors.New("corpus must start with an IDR")
		}
		samples = append(samples, winmedia.Sample{Stamp: stamp, Data: data})
	}
	if len(b) != 0 {
		return nil, errors.New("trailing bytes after final AU")
	}
	return samples, nil
}

func load(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxBytes {
		return nil, errors.New("expected a bounded regular corpus file")
	}
	// Keep the bound even if the file grows between Stat and Read.
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if len(b) > maxBytes {
		return nil, errors.New("corpus exceeds limit")
	}
	return b, err
}

func saveNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
