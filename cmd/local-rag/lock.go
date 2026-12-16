package main

import (
	"database/sql"

	"github.com/sebastianhutter/local-rag-go/internal/config"
	"github.com/sebastianhutter/local-rag-go/internal/db"
)

// heldWriteLock is the shared write lock a CLI command takes before it
// changes the database. It is held for the life of the process -- a CLI
// command is one run -- and the kernel releases it when the process exits,
// however it exits.
var heldWriteLock *db.Lock

// lockDatabaseForWrite takes the shared write lock for cfg's database,
// failing with db.ErrCompactionRunning while a compaction holds it.
func lockDatabaseForWrite(cfg *config.Config) error {
	if heldWriteLock != nil {
		return nil
	}
	l, err := db.LockForWrite(cfg.ExpandedDBPath())
	if err != nil {
		return err
	}
	heldWriteLock = l
	return nil
}

// openConfigAndDBForWrite is openConfigAndDB for commands that change the
// database (index, prune, graph rebuild): it first takes the write lock, so
// such a command never runs alongside a compaction.
func openConfigAndDBForWrite() (*config.Config, *sql.DB, error) {
	cfg, err := config.Load("")
	if err != nil {
		return nil, nil, err
	}
	if err := lockDatabaseForWrite(cfg); err != nil {
		return nil, nil, err
	}
	return openConfigAndDB()
}
