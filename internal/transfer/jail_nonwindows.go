//go:build !windows

package transfer

import "os"

func (p *partial) openFile(create bool) (*os.File, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	return p.dir.fs.OpenFile(p.name, flags, 0600)
}

func (p *partial) publish(name string, overwrite bool) error {
	return p.dir.move(p.name, name, overwrite)
}
