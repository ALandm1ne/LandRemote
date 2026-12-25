//go:build !windows

package winclipboard

func NewWatcher(Options) (*Watcher, error) { return nil, ErrUnsupported }
