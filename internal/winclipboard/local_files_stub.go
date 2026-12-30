//go:build !windows

package winclipboard

import (
	"context"

	"landremote/internal/clipboardwire"
)

func LocalFileOffer(context.Context, clipboardwire.Ref, []string, func() bool) (clipboardwire.FileOffer, clipboardwire.ReadFileRange, error) {
	return clipboardwire.FileOffer{}, nil, ErrUnsupported
}

func (c Content) LocalFileOffer(ctx context.Context, id clipboardwire.Ref, allowed func() bool) (clipboardwire.FileOffer, clipboardwire.ReadFileRange, error) {
	return LocalFileOffer(ctx, id, c.LocalPaths, allowed)
}

func (c Content) NewLocalFileSnapshot(context.Context, clipboardwire.Ref, func() bool) (LocalFileSnapshot, error) {
	return nil, ErrUnsupported
}
