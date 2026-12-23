package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrInMemorySnapshot is returned when a snapshot is requested for an in-memory database.
var ErrInMemorySnapshot = errors.New("snapshots are not supported for :memory: databases")

// StoreHandle abstracts the SQLite store access needed for WAL checkpoints and snapshots.
type StoreHandle interface {
	DB() *sql.DB
	DBPath() string
	SchemaVersion() int
	Lock()
	Unlock()
	RLock()
	RUnlock()
}

// Status reports SQLite journal, size, and freshness metadata.
type Status struct {
	JournalMode   string `json:"journal_mode"`
	DBPath        string `json:"db_path"`
	MemoriesCount int    `json:"memories_count"`
	LastUpdatedAt string `json:"last_updated_at"`
	DBSizeBytes   int64  `json:"db_size_bytes"`
	SchemaVersion int    `json:"schema_version"`
}

// CheckpointResult holds the values returned by PRAGMA wal_checkpoint(TRUNCATE).
type CheckpointResult struct {
	Busy         int `json:"busy"`
	Log          int `json:"log"`
	Checkpointed int `json:"checkpointed"`
}

// SnapshotFile points to a temporary consistent SQLite snapshot on disk.
type SnapshotFile struct {
	Path          string
	Dir           string
	MemoriesCount int
	SnapshotTime  string
}

// Cleanup removes the temporary snapshot directory and file.
func (s *SnapshotFile) Cleanup() error {
	if s == nil || s.Dir == "" {
		return nil
	}
	return os.RemoveAll(s.Dir)
}

// Manager coordinates SQLite WAL checkpoints, status reporting, and snapshots.
type Manager struct {
	store StoreHandle
}

// NewManager constructs a sync Manager for the provided store.
func NewManager(store StoreHandle) *Manager {
	return &Manager{store: store}
}

// Status collects current SQLite WAL and metadata status.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	m.store.RLock()
	defer m.store.RUnlock()

	db := m.store.DB()
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		return Status{}, fmt.Errorf("read journal_mode: %w", err)
	}

	var (
		count       int
		lastUpdated string
	)
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*), COALESCE(MAX(updated_at), '') FROM memories",
	).Scan(&count, &lastUpdated); err != nil {
		return Status{}, fmt.Errorf("read memories summary: %w", err)
	}

	dbPath := m.store.DBPath()
	var sizeBytes int64
	if dbPath != ":memory:" {
		if info, err := os.Stat(dbPath); err == nil {
			sizeBytes = info.Size()
		}
	}

	return Status{
		JournalMode:   journalMode,
		DBPath:        dbPath,
		MemoriesCount: count,
		LastUpdatedAt: lastUpdated,
		DBSizeBytes:   sizeBytes,
		SchemaVersion: m.store.SchemaVersion(),
	}, nil
}

// Checkpoint executes PRAGMA wal_checkpoint(TRUNCATE).
func (m *Manager) Checkpoint(ctx context.Context) (CheckpointResult, error) {
	m.store.Lock()
	defer m.store.Unlock()

	var res CheckpointResult
	if err := m.store.DB().QueryRowContext(
		ctx,
		"PRAGMA wal_checkpoint(TRUNCATE);",
	).Scan(&res.Busy, &res.Log, &res.Checkpointed); err != nil {
		return CheckpointResult{}, fmt.Errorf("wal_checkpoint: %w", err)
	}
	return res, nil
}

// CreateSnapshot produces a consistent point-in-time SQLite database file
// using VACUUM INTO in a temporary directory. Callers must call Cleanup.
func (m *Manager) CreateSnapshot(ctx context.Context) (*SnapshotFile, error) {
	if m.store.DBPath() == ":memory:" {
		return nil, ErrInMemorySnapshot
	}

	tmpDir, err := os.MkdirTemp("", "holt-snapshot-*")
	if err != nil {
		return nil, fmt.Errorf("create snapshot temp dir: %w", err)
	}
	snapPath := filepath.Join(tmpDir, "holt-snapshot.db")

	m.store.Lock()
	var count int
	if err := m.store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM memories").Scan(&count); err != nil {
		m.store.Unlock()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("count memories for snapshot: %w", err)
	}

	escaped := strings.ReplaceAll(snapPath, "'", "''")
	if _, err := m.store.DB().ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped)); err != nil {
		m.store.Unlock()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("vacuum into snapshot: %w", err)
	}
	snapshotTime := time.Now().UTC().Format(time.RFC3339)
	m.store.Unlock()

	return &SnapshotFile{
		Path:          snapPath,
		Dir:           tmpDir,
		MemoriesCount: count,
		SnapshotTime:  snapshotTime,
	}, nil
}
