package winclipboard

import (
	"context"
	"io"

	"landremote/internal/clipboardwire"
)

// LocalFileSnapshot binds a private path table to one immutable offer and
// one grant. Close cancels in-flight reads and invalidates all open readers.
type LocalFileSnapshot interface {
	Offer() clipboardwire.FileOffer
	ReadRange(context.Context, clipboardwire.FileContentPullReq, []byte) (int, error)
	OpenReader(context.Context, uint32) (io.ReadCloser, error)
	Revalidate(context.Context) error
	Close() error
}

// NewLocalFileSnapshot enumerates metadata only. Each independent transfer
// gets its own snapshot. For a clipboard copy use Content.NewLocalFileSnapshot
// so sequence changes also revalidate the clipboard owner and ordered paths.
func NewLocalFileSnapshot(ctx context.Context, id clipboardwire.Ref, paths []string, allowed func() bool) (LocalFileSnapshot, error) {
	return (Content{LocalPaths: paths}).NewLocalFileSnapshot(ctx, id, allowed)
}
