package db

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrCompactionRunning is returned when a write run (index, prune, graph
// rebuild) is refused because a compaction holds the database.
var ErrCompactionRunning = errors.New("a database compaction is in progress; try again when it has finished")

// ErrIndexRunning is returned when a compaction is refused because an index,
// prune or graph run holds the database.
var ErrIndexRunning = errors.New("an index run is in progress; compact once it has finished")

// Lock is an advisory lock on a database's companion lock file. Release it
// when the guarded work is done; releasing twice is harmless.
type Lock struct {
	f *os.File
}

// Release drops the lock.
func (l *Lock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// LockPath returns the lock file guarding dbPath.
func LockPath(dbPath string) string { return dbPath + ".lock" }

// LockForWrite takes the shared lock that index, prune and graph runs hold.
//
// Several such runs may hold it at once -- they already coexist through
// SQLite's own locking -- but none can start while a compaction holds the
// exclusive lock, and a compaction cannot start while any of them runs. The
// lock is a flock on a separate file, so it works across processes (CLI,
// GUI, the MCP server) and between distinct descriptors in one process, and
// the kernel releases it if the holder dies.
func LockForWrite(dbPath string) (*Lock, error) {
	return takeLock(dbPath, syscall.LOCK_SH, ErrCompactionRunning)
}

// LockForCompaction takes the exclusive lock a compaction needs.
func LockForCompaction(dbPath string) (*Lock, error) {
	return takeLock(dbPath, syscall.LOCK_EX, ErrIndexRunning)
}

func takeLock(dbPath string, how int, busy error) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}
	f, err := os.OpenFile(LockPath(dbPath), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, busy
		}
		return nil, fmt.Errorf("lock database: %w", err)
	}
	return &Lock{f: f}, nil
}
