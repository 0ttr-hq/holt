package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func assertSQLitePragmas(t *testing.T, ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, wantJournalMode string, wantQueryOnly bool) {
	t.Helper()

	var journalMode string
	if err := q.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, wantJournalMode) {
		t.Fatalf("PRAGMA journal_mode = %q, want %q", journalMode, wantJournalMode)
	}

	var synchronous int
	if err := q.QueryRowContext(ctx, "PRAGMA synchronous;").Scan(&synchronous); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if synchronous != 1 {
		t.Fatalf("PRAGMA synchronous = %d, want 1 (NORMAL)", synchronous)
	}

	var busyTimeout int
	if err := q.QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout < DefaultBusyTimeoutMS {
		t.Fatalf("PRAGMA busy_timeout = %d, want >= %d", busyTimeout, DefaultBusyTimeoutMS)
	}

	var foreignKeys int
	if err := q.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1 (ON)", foreignKeys)
	}

	if wantQueryOnly {
		var queryOnly int
		if err := q.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&queryOnly); err != nil {
			t.Fatalf("PRAGMA query_only: %v", err)
		}
		if queryOnly != 1 {
			t.Fatalf("PRAGMA query_only = %d, want 1 (ON)", queryOnly)
		}
	}
}

func TestSQLitePragmasFileBackedAndPooledConns(t *testing.T) {
	ctx := context.Background()

	// File-backed DB including spaces in path verifies URI encoding and WAL pragmas.
	dbPath := filepath.Join(t.TempDir(), "holt db dir", "memory store.db")
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open file-backed db: %v", err)
	}
	defer st.Close()

	if st.DBPath() != dbPath {
		t.Fatalf("DBPath() = %q, want %q", st.DBPath(), dbPath)
	}
	if st.readDB == st.db {
		t.Fatalf("expected dedicated read pool for file-backed db")
	}

	// Verify pragmas on writer connection.
	assertSQLitePragmas(t, ctx, st.db, "wal", false)

	// Hold multiple concurrent connections from readDB so SQLite opens distinct
	// pooled connections, and verify every single one receives the DSN pragmas.
	const numConns = 4
	conns := make([]*sql.Conn, 0, numConns)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := range numConns {
		c, err := st.readDB.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire readDB conn %d: %v", i, err)
		}
		conns = append(conns, c)
		assertSQLitePragmas(t, ctx, c, "wal", true)
	}

	// Verify in-memory DB pragmas and shared single connection.
	memStore, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open :memory: db: %v", err)
	}
	defer memStore.Close()

	if memStore.readDB != memStore.db {
		t.Fatalf("expected :memory: db to share single connection")
	}
	assertSQLitePragmas(t, ctx, memStore.db, "memory", false)
}

func TestConcurrent40WorkersMixedStoreAndRecallFileBacked(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent40.db")

	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		return deterministicVector(text), nil
	}}
	st, err := Open(dbPath, emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	const (
		numWorkers       = 40
		opsPerWorker     = 5
		sharedRaceScope  = "project:concurrent-race"
		unseenQueryScope = "profile:never-created-reader"
	)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}

	start := make(chan struct{})
	for w := range numWorkers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			<-start

			workerScope := fmt.Sprintf("profile:worker-%02d", workerID)

			// Recall from an unseen namespace before any writes must return empty, no error.
			if res, err := st.Search(ctx, SearchParams{
				Query:   "deploy",
				Bucket:  "team",
				Scope:   unseenQueryScope,
				Limit:   10,
				NoTrack: true,
			}); err != nil {
				recordErr(fmt.Errorf("worker %d unseen search: %w", workerID, err))
			} else if len(res.Results) != 0 {
				recordErr(fmt.Errorf("worker %d unseen search got %d results, want 0", workerID, len(res.Results)))
			}

			for op := range opsPerWorker {
				scope := workerScope
				if op == 0 {
					// All 40 workers race to auto-create the same unseen namespace simultaneously.
					scope = sharedRaceScope
				}
				rec, _, err := st.UpsertMemory(ctx, UpsertInput{
					Bucket:        "team",
					Scope:         scope,
					Title:         fmt.Sprintf("Worker %d note %d", workerID, op),
					Content:       fmt.Sprintf("The deploy port for worker-%02d is %d and database uses sqlite WAL.", workerID, 8000+workerID*10+op),
					Tags:          []string{"sqlite", "concurrency"},
					SourceHarness: fmt.Sprintf("worker-%02d", workerID),
					SourceRef:     fmt.Sprintf("task/1356/w%d/%d", workerID, op),
					AuthorProfile: fmt.Sprintf("worker-%02d", workerID),
				})
				if err != nil {
					recordErr(fmt.Errorf("worker %d op %d upsert: %w", workerID, op, err))
					continue
				}

				// Mixed tracked search, recent list, index, and batch fetch.
				if _, err := st.Search(ctx, SearchParams{
					Query:  "sqlite WAL",
					Bucket: "team",
					Scope:  scope,
					Limit:  10,
				}); err != nil {
					recordErr(fmt.Errorf("worker %d op %d search: %w", workerID, op, err))
				}
				if _, err := st.Search(ctx, SearchParams{
					Query:   "",
					Bucket:  "team",
					Profile: fmt.Sprintf("worker-%02d", workerID),
					Limit:   10,
				}); err != nil {
					recordErr(fmt.Errorf("worker %d op %d recent list: %w", workerID, op, err))
				}
				if _, err := st.Index(ctx, IndexParams{
					Query:  "deploy",
					Bucket: "team",
					Scope:  scope,
					Limit:  20,
				}); err != nil {
					recordErr(fmt.Errorf("worker %d op %d index: %w", workerID, op, err))
				}
				if batch, err := st.BatchGetMemories(ctx, []string{rec.ID, "missing-id"}, workerScope, WithNoTrack(true)); err != nil {
					recordErr(fmt.Errorf("worker %d op %d batch: %w", workerID, op, err))
				} else if batch.Count != 1 {
					recordErr(fmt.Errorf("worker %d op %d batch count=%d want 1", workerID, op, batch.Count))
				}
			}
		}(w)
	}

	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("concurrent 40-worker run hit %d errors (first: %v)", len(errs), errs[0])
	}

	total, err := st.Count(ctx)
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	wantTotal := numWorkers * opsPerWorker
	if total != wantTotal {
		t.Fatalf("Count() = %d, want %d", total, wantTotal)
	}

	// Verify shared race namespace and all 40 worker namespaces exist, while unseen reader namespace does not.
	if exists, err := st.NamespaceExists(ctx, "team", sharedRaceScope); err != nil || !exists {
		t.Fatalf("NamespaceExists(%q) = (%v, %v), want (true, nil)", sharedRaceScope, exists, err)
	}
	if exists, err := st.NamespaceExists(ctx, "team", unseenQueryScope); err != nil || exists {
		t.Fatalf("NamespaceExists(%q) = (%v, %v), want (false, nil)", unseenQueryScope, exists, err)
	}
	namespaces, err := st.ListNamespaces(ctx, "team")
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	if len(namespaces) != numWorkers+1 {
		t.Fatalf("ListNamespaces count = %d, want %d", len(namespaces), numWorkers+1)
	}
}

func TestConcurrentMultiStoreHandlesNoSQLiteBusy(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "multistore.db")

	// Pre-initialize schema once, then open multiple independent Store handles
	// pointing at the same SQLite file to exercise WAL + busy_timeout + BEGIN IMMEDIATE.
	seedStore, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open seedStore: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("Close seedStore: %v", err)
	}

	const (
		numHandles   = 8
		opsPerHandle = 6
	)
	stores := make([]*Store, numHandles)
	for i := range numHandles {
		st, err := Open(dbPath, nil)
		if err != nil {
			for j := range i {
				_ = stores[j].Close()
			}
			t.Fatalf("Open handle %d: %v", i, err)
		}
		st.SetDedupThreshold(0)
		stores[i] = st
	}
	defer func() {
		for _, st := range stores {
			_ = st.Close()
		}
	}()

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	start := make(chan struct{})
	for h, st := range stores {
		wg.Add(1)
		go func(handleID int, s *Store) {
			defer wg.Done()
			<-start
			for op := range opsPerHandle {
				_, _, err := s.UpsertMemory(ctx, UpsertInput{
					Bucket:  "team",
					Scope:   "shared-multistore",
					Title:   fmt.Sprintf("Handle %d write %d", handleID, op),
					Content: fmt.Sprintf("Multi-handle write %d-%d sets timeout to 5000ms.", handleID, op),
				})
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("handle %d op %d upsert: %w", handleID, op, err))
					mu.Unlock()
					continue
				}
				if _, err := s.Search(ctx, SearchParams{
					Query:   "timeout",
					Bucket:  "team",
					Scope:   "shared-multistore",
					Limit:   10,
					NoTrack: true,
				}); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("handle %d op %d search: %w", handleID, op, err))
					mu.Unlock()
				}
			}
		}(h, st)
	}

	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("multi-store concurrent access hit %d errors (first: %v)", len(errs), errs[0])
	}

	cnt, err := stores[0].Count(ctx)
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if cnt != numHandles*opsPerHandle {
		t.Fatalf("Count() = %d, want %d", cnt, numHandles*opsPerHandle)
	}
}
