//go:build windows

package wintransfer

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"

	"landremote/internal/dropwire"
	"landremote/internal/interactiondiag"
	"landremote/internal/transfer"
)

type directoryID struct {
	volume uint64
	file   [16]byte
}

// PinnedDirectory retains every ancestor without FILE_SHARE_DELETE. Windows
// operations borrow the final handle only while the owning target or ticket
// is locked. The local path is used solely to detect changed mount mappings.
type PinnedDirectory struct {
	user    *UserContext
	path    string
	chain   directory
	ids     []directoryID
	session func() error
}

func readDirectoryID(h windows.Handle) (directoryID, error) {
	var id directoryID
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err != nil {
		return directoryID{}, err
	}
	if id.file == [16]byte{} || id.volume == 0 {
		return directoryID{}, ErrDropTicket
	}
	return id, nil
}

// Called in the same impersonation scope as the trusted shell lookup.
func pinDirectory(u *UserContext, path string, session func() error) (*PinnedDirectory, error) {
	// An attributes-only open does not participate in delete sharing on
	// NTFS. Request directory-read access so even an empty target is pinned
	// against rename during the interval before the first temporary file.
	chain, err := pinWithAccess(path, windows.FILE_READ_ATTRIBUTES|windows.FILE_LIST_DIRECTORY)
	if err != nil {
		return nil, err
	}
	p := &PinnedDirectory{user: u, path: path, chain: chain, ids: make([]directoryID, len(chain)), session: session}
	for i, h := range chain {
		p.ids[i], err = readDirectoryID(h)
		if err != nil {
			return nil, errors.Join(err, p.Close())
		}
	}
	return p, nil
}

func (p *PinnedDirectory) Close() error {
	chain := p.chain
	p.chain = nil
	if err := chain.closeWith(windows.CloseHandle); err != nil {
		return errors.Join(transfer.ErrTempClose, err)
	}
	return nil
}

func (p *PinnedDirectory) checkClaim() error {
	return WithUserImpersonation(p.user, p.validate)
}

// Verify the retained handles and the current route to them. Never use a
// re-opened handle for writing, even if its file ID matched.
func (p *PinnedDirectory) validate() (err error) {
	if len(p.chain) == 0 || p.session == nil {
		return ErrDropTicket
	}
	if err := p.session(); err != nil {
		return err
	}
	fresh, err := pin(p.path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, fresh.closeWith(windows.CloseHandle)) }()
	if len(fresh) != len(p.chain) {
		return ErrDropTicket
	}
	for i, want := range p.ids {
		for _, h := range [...]windows.Handle{fresh[i], p.chain[i]} {
			got, err := readDirectoryID(h)
			if err != nil || got != want {
				return errors.Join(ErrDropTicket, err)
			}
		}
	}
	return nil
}

func (p *PinnedDirectory) create(t *DiskRouteTicket, f transfer.OfferFile) (*transfer.Incoming, error) {
	var part *temp
	err := WithUserImpersonation(p.user, func() error {
		if err := p.validate(); err != nil {
			return err
		}
		if err := t.checkGrant(); err != nil {
			return err
		}
		var err error
		part, err = (Store{User: p.user}).openTemp(p.chain, p.path, f)
		return err
	})
	if err != nil {
		return nil, err
	}
	part.ticket = t
	return transfer.NewIncoming(part, f.Size), nil
}

func (t *DiskRouteTicket) write(part *temp, data []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State != TicketClaimed || !t.creating {
		return 0, ErrDropTicket
	}
	if err := t.pin.session(); err != nil {
		return 0, errors.Join(err, t.abort(dropwire.ReasonDesktopChanged))
	}
	if err := t.checkGrant(); err != nil {
		return 0, err
	}
	return part.file.Write(data)
}

// Called after Sync and for every collision retry. Holding mu through rename
// orders the irreversible publication against Abort and the published count.
func (t *DiskRouteTicket) publish(part *temp, name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.State != TicketClaimed || !t.creating {
		return ErrDropTicket
	}
	if err := t.pin.validate(); err != nil {
		return err
	}
	if err := t.checkGrant(); err != nil {
		return err
	}
	t.status.PublishStarted = true
	interactiondiag.Record(t.event(interactiondiag.TicketPublishBegin))
	if err := part.rename(name); err != nil {
		return err
	}
	t.status.PublishedFiles++
	t.creating = false
	interactiondiag.Record(t.event(interactiondiag.TicketPublished))
	return nil
}
