//go:build unix

package trace

import (
	"os"
	"syscall"
)

// fileLock is an advisory whole-file flock. Cross-process single-flight
// for the uploader: several processes can share one config dir, and
// each process starts an uploader — without the
// lock they would race on the same trace files (duplicate batches with
// different batch_ids, clobbered watermarks). Non-blocking: contention
// means another process is mid-flush, and this one simply skips the
// cycle. The kernel releases the lock if the holder crashes.
type fileLock struct {
	f *os.File
}

// tryLock acquires the exclusive lock or returns nil immediately.
func tryLock(path string) *fileLock {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil // lock file unwritable → degrade to no lock, best effort
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil
	}
	return &fileLock{f: f}
}

// Release drops the lock.
func (l *fileLock) Release() {
	if l == nil {
		return
	}
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}
