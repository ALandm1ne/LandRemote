//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"sync"
)

var updateDomains sync.Map

func validUpdateDomain(file string) bool { return file != "" }

func tryUpdateLock(file string, offset uint32, exclusive bool) (func(), error) {
	dir := filepath.Dir(file)
	if prepareUpdateDir(dir) != nil {
		return nil, errUpdateConfig
	}
	domain, _ := updateDomains.LoadOrStore(dir, new([4]sync.RWMutex))
	lock := &domain.(*[4]sync.RWMutex)[offset]
	if exclusive {
		if lock.TryLock() {
			return sync.OnceFunc(lock.Unlock), nil
		}
	} else if lock.TryRLock() {
		return sync.OnceFunc(lock.RUnlock), nil
	}
	return nil, errControlBusy
}

func replaceUpdateFile(from, to string) error { return os.Rename(from, to) }

func regularUpdateFile(path string) bool {
	info, err := os.Lstat(path)
	return os.IsNotExist(err) || err == nil && info.Mode().IsRegular()
}
