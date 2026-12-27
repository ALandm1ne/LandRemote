package winsecurestore

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"unsafe"

	"golang.org/x/sys/windows"
)

const maxPayload = 64 << 20

func readHandle(obj *object, limit int) ([]byte, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(obj.h, &info); err != nil {
		return nil, err
	}
	if info.FileSizeHigh != 0 || uint64(info.FileSizeLow) > uint64(limit) {
		return nil, ErrUntrusted
	}
	buf := make([]byte, int(info.FileSizeLow))
	var n uint32
	if err := windows.ReadFile(obj.h, buf, &n, nil); err != nil {
		return nil, err
	}
	if n != info.FileSizeLow {
		return nil, io.ErrUnexpectedEOF
	}
	if err := windows.GetFileInformationByHandle(obj.h, &info); err != nil {
		return nil, err
	}
	if info.FileSizeHigh != 0 || info.FileSizeLow != n {
		return nil, ErrUntrusted
	}
	return buf, nil
}

func readFile(dir *object, name string, limit int, expected *ObjectIdentity) ([]byte, error) {
	obj, err := machineChild(dir, name, File, fileRead, false, expected)
	if err != nil {
		return nil, err
	}
	data, err := readHandle(obj, limit)
	if err = errors.Join(err, obj.recheck(), obj.Close()); err != nil {
		return nil, err
	}
	return data, nil
}

// FILE_RENAME_INFORMATION with bounded inline UTF-16 storage. Keep both the
// source file and destination directory pinned, without re-resolving paths.
type renameInformation struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [256]uint16
}

func renameRelative(h, parent windows.Handle, name string, replace bool) error {
	var info renameInformation
	w, err := windows.UTF16FromString(name)
	if err != nil || len(w) > len(info.FileName) || !filepathLeaf(name) {
		return fs.ErrInvalid
	}
	if replace {
		info.ReplaceIfExists = windows.FILE_RENAME_REPLACE_IF_EXISTS
	}
	info.RootDirectory = parent
	info.FileNameLength = uint32(copy(info.FileName[:], w[:len(w)-1]) * 2)
	length := uint32(unsafe.Offsetof(info.FileName)) + info.FileNameLength
	var status windows.IO_STATUS_BLOCK
	return ntError(windows.NtSetInformationFile(h, &status, (*byte)(unsafe.Pointer(&info)), length, windows.FileRenameInformation))
}

func writeAndFlush(h windows.Handle, data []byte) error {
	var n uint32
	if err := windows.WriteFile(h, data, &n, nil); err != nil {
		return err
	}
	if int(n) != len(data) {
		return io.ErrShortWrite
	}
	return windows.FlushFileBuffers(h)
}

// The caller holds the state writer lock (or exclusive bootstrap). Failures
// after the rename are ambiguous: only a verified recovery read can resolve
// them. Never replace CURRENT with the previous bytes as error handling.
func publish(dir *object, name string, data []byte, replace bool) (err error) {
	if len(data) == 0 || len(data) > maxPayload {
		return fs.ErrInvalid
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp, err := machineChild(dir, "staging-"+hex.EncodeToString(nonce[:]), File, fileWrite|windows.DELETE, true, nil)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			err = errors.Join(err, markForDeletion(tmp.h))
		}
		err = errors.Join(err, tmp.Close())
	}()
	if err = writeAndFlush(tmp.h, data); err != nil {
		return err
	}
	if err = errors.Join(tmp.recheck(), dir.recheck()); err != nil {
		return err
	}
	if err = renameRelative(tmp.h, dir.h, name, replace); err != nil {
		return err
	}
	renamed = true
	if err = errors.Join(windows.FlushFileBuffers(tmp.h), tmp.recheck(), tmp.Close()); err != nil {
		return err
	}
	got, err := readFile(dir, name, len(data), &tmp.id)
	if err != nil || !bytes.Equal(got, data) {
		return errors.Join(ErrUntrusted, err)
	}
	return nil
}
