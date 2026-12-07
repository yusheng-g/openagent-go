//go:build windows

package trace

// tryLock degrades to a no-op on Windows: the lock only protects the
// multi-process-shared-config-dir case, and server deployments run
// on Linux.
func tryLock(path string) *fileLock { return nil }

type fileLock struct{}

func (l *fileLock) Release() {}
