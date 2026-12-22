package sync

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
	_ "modernc.org/sqlite"
)

func TestSyncStatusCheckpointAndSnapshot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "holt.db")

	st, err := store.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, store.UpsertInput{
		ID:            "snap-1",
		Bucket:        "team",
		Scope:         "myproject",
		Title:         "Snapshot test",
		Content:       "Verify VACUUM INTO produces a valid SQLite snapshot.",
		Tags:          []string{"sync"},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	mgr := NewManager(st)

	status, err := mgr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if strings.ToLower(status.JournalMode) != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", status.JournalMode)
	}
	if status.MemoriesCount != 1 || status.LastUpdatedAt == "" || status.DBSizeBytes <= 0 {
		t.Fatalf("unexpected sync status: %+v", status)
	}
	if status.SchemaVersion != store.SchemaVersion {
		t.Fatalf("expected schema_version=%d, got %d", store.SchemaVersion, status.SchemaVersion)
	}

	cp, err := mgr.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if cp.Busy != 0 {
		t.Fatalf("expected busy=0 on checkpoint, got %+v", cp)
	}

	snap, err := mgr.CreateSnapshot(ctx)
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	snapPath := snap.Path
	if snap.MemoriesCount != 1 || snap.SnapshotTime == "" {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}

	// Open the snapshot independently and verify the memory exists.
	snapDB, err := sql.Open("sqlite", snapPath)
	if err != nil {
		t.Fatalf("open snapshot db: %v", err)
	}
	var title string
	if err := snapDB.QueryRow("SELECT title FROM memories WHERE id = 'snap-1'").Scan(&title); err != nil {
		_ = snapDB.Close()
		t.Fatalf("query snapshot db: %v", err)
	}
	_ = snapDB.Close()
	if title != "Snapshot test" {
		t.Fatalf("unexpected title in snapshot: %q", title)
	}

	if err := snap.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot file removed after Cleanup, stat err=%v", err)
	}
}

func TestSnapshotRejectsInMemoryDB(t *testing.T) {
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mgr := NewManager(st)
	_, err = mgr.CreateSnapshot(context.Background())
	if !errors.Is(err, ErrInMemorySnapshot) {
		t.Fatalf("expected ErrInMemorySnapshot, got %v", err)
	}
}
