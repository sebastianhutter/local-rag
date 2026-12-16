package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const testDims = 32

// buildFragmentedDB creates a database holding n embeddings, then deletes
// about 70% of them in a pattern scattered across every chunk and appends a
// further batch -- the shape re-indexing leaves behind. It returns the path.
func buildFragmentedDB(t *testing.T, n int) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "rag.db")
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := InitSchema(conn, testDims); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO collections (id, name, collection_type) VALUES (1, 'c', 'project')`)
	mustExec(t, conn, `INSERT INTO sources (id, collection_id, source_type, source_path) VALUES (1, 1, 'markdown', '/a.md')`)

	rng := rand.New(rand.NewSource(1))
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	insert := func(i int) {
		res, err := tx.Exec(`INSERT INTO documents (source_id, collection_id, chunk_index, content) VALUES (1, 1, ?, 'x')`, i)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		vec := make([]float32, testDims)
		for j := range vec {
			vec[j] = rng.Float32()*2 - 1
		}
		r, err := tx.Exec("INSERT INTO vec_documents (embedding, document_id) VALUES (?, ?)", ser(vec), id)
		if err != nil {
			t.Fatal(err)
		}
		rowid, _ := r.LastInsertId()
		if _, err := tx.Exec("INSERT INTO vec_documents_bin (rowid, embedding, document_id) VALUES (?, vec_quantize_binary(?), ?)", rowid, ser(vec), id); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		insert(i)
	}
	// Delete 70%, scattered: keep rows whose rowid hashes into the top 30%.
	for _, table := range vecTables {
		if _, err := tx.Exec("DELETE FROM " + table + " WHERE (rowid * 7919) % 10 < 7"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec("DELETE FROM documents WHERE id NOT IN (SELECT document_id FROM vec_documents_bin)"); err != nil {
		t.Fatal(err)
	}
	for i := n; i < n+n/10; i++ {
		insert(i)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func mustExec(t *testing.T, conn *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

type snapRow struct {
	doc         int64
	emb, binary []byte
}

// snapshot reads both vector tables into rowid -> row, failing if the two
// tables' rowids or document ids disagree.
func snapshot(t *testing.T, dbPath string) map[int64]snapRow {
	t.Helper()
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	out := map[int64]snapRow{}
	rows, err := conn.Query("SELECT rowid, document_id, embedding FROM vec_documents")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, doc int64
		var emb []byte
		rows.Scan(&id, &doc, &emb)
		out[id] = snapRow{doc: doc, emb: emb}
	}
	rows.Close()
	rows, err = conn.Query("SELECT rowid, document_id, embedding FROM vec_documents_bin")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for rows.Next() {
		var id, doc int64
		var emb []byte
		rows.Scan(&id, &doc, &emb)
		r, ok := out[id]
		if !ok || r.doc != doc {
			t.Fatalf("binary rowid %d (doc %d) has no matching float row", id, doc)
		}
		r.binary = emb
		out[id] = r
		seen++
	}
	rows.Close()
	if seen != len(out) {
		t.Fatalf("binary table has %d rows, float table %d", seen, len(out))
	}
	return out
}

func sameSnapshot(t *testing.T, want, got map[int64]snapRow) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("row count changed: %d -> %d", len(want), len(got))
	}
	for id, w := range want {
		g, ok := got[id]
		if !ok {
			t.Fatalf("rowid %d lost", id)
		}
		if g.doc != w.doc || !bytes.Equal(g.emb, w.emb) || !bytes.Equal(g.binary, w.binary) {
			t.Fatalf("rowid %d changed", id)
		}
	}
}

func plentyOfSpace(string) (int64, error) { return math.MaxInt64 / 2, nil }

func statsOf(t *testing.T, dbPath string) CompactionStats {
	t.Helper()
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st, err := GetCompactionStats(conn, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestCompactionStats(t *testing.T) {
	dbPath := buildFragmentedDB(t, 5000)
	st := statsOf(t, dbPath)

	if st.LiveRows != 2000 {
		t.Errorf("live rows = %d, want 2000 (1500 kept + 500 appended)", st.LiveRows)
	}
	// 5000 rows fill five chunks. The appended rows reuse holes in the newest
	// chunk -- the only one vec0 searches for free slots -- so no sixth chunk.
	if st.ChunkSize != 1024 || st.AllocatedSlots != 5*1024 {
		t.Errorf("chunks: size %d, allocated %d; want 1024 and %d", st.ChunkSize, st.AllocatedSlots, 5*1024)
	}
	// 2000 live rows need two chunks; the other three are dead weight.
	if st.DeadSlots != 3*1024 {
		t.Errorf("dead slots = %d, want %d", st.DeadSlots, 3*1024)
	}
	// float (32*4) + binary (32/8) + one int64 metadata column per table.
	if want := int64(testDims*4 + testDims/8 + 2*8); st.SlotBytes != want {
		t.Errorf("slot bytes = %d, want %d", st.SlotBytes, want)
	}
	if st.DeadShare() != 0.6 {
		t.Errorf("dead share = %.2f", st.DeadShare())
	}
}

// Rowids and document ids must survive exactly, in both tables, and the
// dead slots must be gone.
func TestCompactPreservesRows(t *testing.T) {
	dbPath := buildFragmentedDB(t, 5000)
	before := snapshot(t, dbPath)

	var phases []string
	res, err := Compact(context.Background(), dbPath, CompactOptions{
		FreeSpace: plentyOfSpace,
		Progress:  func(p string, _, _ int64) { phases = append(phases, p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.VectorsRebuilt || !res.Vacuumed {
		t.Fatalf("result = %+v", res)
	}
	sameSnapshot(t, before, snapshot(t, dbPath))

	if res.After.AllocatedSlots != 2*1024 || res.After.DeadSlots != 0 {
		t.Errorf("after: allocated %d dead %d", res.After.AllocatedSlots, res.After.DeadSlots)
	}
	if res.After.FileBytes >= res.Before.FileBytes {
		t.Errorf("file did not shrink: %d -> %d", res.Before.FileBytes, res.After.FileBytes)
	}
	if _, err := os.Stat(StagePath(dbPath)); !os.IsNotExist(err) {
		t.Errorf("stage file left behind: %v", err)
	}
	if len(phases) == 0 || phases[len(phases)-1] != "done" {
		t.Errorf("progress phases = %v", phases)
	}

	// New inserts keep the two tables aligned.
	conn, _ := Open(dbPath)
	defer conn.Close()
	if err := InsertEmbedding(conn, 999999, ser(make([]float32, testDims))); err != nil {
		t.Fatal(err)
	}
	var a, b int64
	conn.QueryRow("SELECT rowid FROM vec_documents WHERE document_id = 999999").Scan(&a)
	conn.QueryRow("SELECT rowid FROM vec_documents_bin WHERE document_id = 999999").Scan(&b)
	if a == 0 || a != b {
		t.Errorf("new insert rowids: float %d, binary %d", a, b)
	}

	// A second run finds nothing to do.
	res, err = Compact(context.Background(), dbPath, CompactOptions{FreeSpace: plentyOfSpace})
	if err != nil {
		t.Fatal(err)
	}
	if res.VectorsRebuilt {
		t.Error("second run rebuilt again")
	}
}

// An error after the originals were dropped must roll everything back.
func TestCompactFailureLeavesDatabaseIntact(t *testing.T) {
	for _, hook := range []string{"afterStage", "beforeCommit"} {
		t.Run(hook, func(t *testing.T) {
			dbPath := buildFragmentedDB(t, 3000)
			before := snapshot(t, dbPath)
			stBefore := statsOf(t, dbPath)

			boom := errors.New("boom")
			opts := CompactOptions{FreeSpace: plentyOfSpace}
			if hook == "afterStage" {
				opts.hooks.afterStage = func() error { return boom }
			} else {
				opts.hooks.beforeCommit = func() error { return boom }
			}
			if _, err := Compact(context.Background(), dbPath, opts); !errors.Is(err, boom) {
				t.Fatalf("err = %v, want boom", err)
			}
			sameSnapshot(t, before, snapshot(t, dbPath))
			if st := statsOf(t, dbPath); st.AllocatedSlots != stBefore.AllocatedSlots {
				t.Errorf("allocated slots changed: %d -> %d", stBefore.AllocatedSlots, st.AllocatedSlots)
			}
			if _, err := os.Stat(StagePath(dbPath)); !os.IsNotExist(err) {
				t.Errorf("stage file left behind")
			}
		})
	}
}

// crashEnv makes the test binary act as a compaction that dies mid-run.
const crashEnv = "LOCAL_RAG_COMPACT_CRASH_DB"

// TestCompactCrashHelper is not a test of its own: when crashEnv is set it
// runs a compaction and kills the process just before COMMIT, after the old
// tables were dropped and the new ones filled.
func TestCompactCrashHelper(t *testing.T) {
	dbPath := os.Getenv(crashEnv)
	if dbPath == "" {
		t.Skip("helper process only")
	}
	_, _ = Compact(context.Background(), dbPath, CompactOptions{
		FreeSpace: plentyOfSpace,
		hooks: compactHooks{
			// A tiny page cache forces the transaction to spill into the WAL,
			// so the crash really leaves uncommitted frames behind.
			afterBegin: func(ctx context.Context, c *sql.Conn) error {
				_, err := c.ExecContext(ctx, "PRAGMA cache_size = 10")
				return err
			},
			beforeCommit: func() error { os.Exit(3); return nil },
		},
	})
	t.Fatal("compaction was expected to crash")
}

// A process killed mid-compaction must leave the original database usable.
func TestCompactCrashLeavesDatabaseIntact(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a subprocess")
	}
	dbPath := buildFragmentedDB(t, 3000)
	before := snapshot(t, dbPath)

	cmd := exec.Command(os.Args[0], "-test.run=^TestCompactCrashHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), crashEnv+"="+dbPath)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("helper did not crash as planned: %v\n%s", err, out)
	}
	if fi, err := os.Stat(dbPath + "-wal"); err != nil || fi.Size() == 0 {
		t.Logf("note: no WAL frames left by the crash (%v)", err)
	}
	if _, err := os.Stat(StagePath(dbPath)); err != nil {
		t.Errorf("expected the crash to leave a stage file: %v", err)
	}

	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var check string
	conn.QueryRow("PRAGMA integrity_check").Scan(&check)
	conn.Close()
	if check != "ok" {
		t.Fatalf("integrity_check = %q", check)
	}
	sameSnapshot(t, before, snapshot(t, dbPath))

	// The next run cleans up the stage file and succeeds.
	if _, err := Compact(context.Background(), dbPath, CompactOptions{FreeSpace: plentyOfSpace}); err != nil {
		t.Fatal(err)
	}
	sameSnapshot(t, before, snapshot(t, dbPath))
	if _, err := os.Stat(StagePath(dbPath)); !os.IsNotExist(err) {
		t.Errorf("stage file left behind")
	}
}

func TestCompactRefusesLowDiskSpace(t *testing.T) {
	dbPath := buildFragmentedDB(t, 3000)
	before := snapshot(t, dbPath)
	stBefore := statsOf(t, dbPath)

	_, err := Compact(context.Background(), dbPath, CompactOptions{
		FreeSpace: func(string) (int64, error) { return 1024, nil },
	})
	if !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("err = %v, want ErrInsufficientSpace", err)
	}
	sameSnapshot(t, before, snapshot(t, dbPath))
	if st := statsOf(t, dbPath); st.AllocatedSlots != stBefore.AllocatedSlots {
		t.Error("allocated slots changed")
	}
}

func TestCompactLocks(t *testing.T) {
	dbPath := buildFragmentedDB(t, 2000)

	// Index runs share the lock with each other.
	a, err := LockForWrite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LockForWrite(dbPath)
	if err != nil {
		t.Fatalf("second index lock: %v", err)
	}
	if _, err := Compact(context.Background(), dbPath, CompactOptions{FreeSpace: plentyOfSpace}); !errors.Is(err, ErrIndexRunning) {
		t.Fatalf("compact during index: err = %v", err)
	}
	a.Release()
	b.Release()
	b.Release() // harmless

	// While compaction runs, index runs are refused.
	var lockErr error
	_, err = Compact(context.Background(), dbPath, CompactOptions{
		FreeSpace: plentyOfSpace,
		hooks: compactHooks{afterStage: func() error {
			l, err := LockForWrite(dbPath)
			if err == nil {
				l.Release()
			}
			lockErr = err
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(lockErr, ErrCompactionRunning) {
		t.Fatalf("index during compaction: err = %v", lockErr)
	}
	// And are allowed again afterwards.
	l, err := LockForWrite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
}

// Readers on another connection keep working mid-compaction and see the old
// tables until the rebuild commits.
func TestCompactConcurrentReads(t *testing.T) {
	dbPath := buildFragmentedDB(t, 3000)
	reader, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	query := ser(make([]float32, testDims))
	knn := func() (int, error) {
		rows, err := reader.Query(`SELECT rowid FROM vec_documents_bin
			WHERE embedding MATCH vec_quantize_binary(?) AND k = 10`, query)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			n++
		}
		return n, rows.Err()
	}

	readDuring := func() error {
		if err := InitSchema(reader, testDims); err != nil { // what every MCP call does
			return err
		}
		n, err := knn()
		if err == nil && n != 10 {
			err = errors.New("short result")
		}
		return err
	}
	var duringStage, duringSwap error
	_, err = Compact(context.Background(), dbPath, CompactOptions{
		FreeSpace: plentyOfSpace,
		hooks: compactHooks{
			afterStage:   func() error { duringStage = readDuring(); return nil },
			beforeCommit: func() error { duringSwap = readDuring(); return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if duringStage != nil || duringSwap != nil {
		t.Fatalf("reads during compaction failed: stage=%v swap=%v", duringStage, duringSwap)
	}
	if n, err := knn(); err != nil || n != 10 {
		t.Fatalf("read after compaction: n=%d err=%v", n, err)
	}
}

// A database whose vectors are already packed but which carries a freelist
// is only vacuumed.
func TestCompactFreelistOnly(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "rag.db")
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitSchema(conn, testDims); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, "CREATE TABLE filler (b BLOB)")
	for i := 0; i < 50; i++ {
		mustExec(t, conn, "INSERT INTO filler VALUES (zeroblob(65536))")
	}
	mustExec(t, conn, "DROP TABLE filler")
	conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	conn.Close()

	res, err := Compact(context.Background(), dbPath, CompactOptions{FreeSpace: plentyOfSpace})
	if err != nil {
		t.Fatal(err)
	}
	if res.VectorsRebuilt || !res.Vacuumed {
		t.Fatalf("result = %+v", res)
	}
	if res.After.FreelistPages != 0 || res.After.FileBytes >= res.Before.FileBytes {
		t.Errorf("before %d bytes/%d free pages, after %d/%d",
			res.Before.FileBytes, res.Before.FreelistPages, res.After.FileBytes, res.After.FreelistPages)
	}
}

func TestRequiredSpace(t *testing.T) {
	st := CompactionStats{DeadSlots: 1, LiveVectorBytes: 100, EstAfterBytes: 1000}
	req := RequiredSpace(st, filepath.Join(t.TempDir(), "rag.db"))
	if req.DBBytes+req.TempBytes < 1000 {
		t.Errorf("requirement too small: %+v", req)
	}
	if err := CheckSpace(req, func(string) (int64, error) { return 10, nil }); !errors.Is(err, ErrInsufficientSpace) {
		t.Errorf("err = %v", err)
	}
	if err := CheckSpace(req, plentyOfSpace); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestRetarget(t *testing.T) {
	ddl := "CREATE VIRTUAL TABLE vec_documents USING vec0(\n embedding float[8],\n document_id INTEGER\n)"
	got, err := retarget(ddl, "vec_documents", "stage.vec_documents")
	if err != nil {
		t.Fatal(err)
	}
	want := "CREATE VIRTUAL TABLE stage.vec_documents USING vec0(\n embedding float[8],\n document_id INTEGER\n)"
	if got != want {
		t.Errorf("got %q", got)
	}
}

// The chunk scan must return exactly what vec0's own read path returns, for
// both column types, on a table full of holes.
func TestScanVec0MatchesOfficialRead(t *testing.T) {
	dbPath := buildFragmentedDB(t, 5000)
	want := snapshot(t, dbPath)
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c, err := conn.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	noop := func(string, int64, int64) {}
	for _, table := range vecTables {
		seen := 0
		_, err := readChecked(context.Background(), c, "main."+table, 0, "", noop, func(r vecRow) error {
			w, ok := want[r.rowid]
			wantEmb := w.emb
			if table == "vec_documents_bin" {
				wantEmb = w.binary
			}
			if !ok || w.doc != r.docID || !bytes.Equal(wantEmb, r.emb) {
				t.Fatalf("%s rowid %d: scan disagrees with vec0", table, r.rowid)
			}
			seen++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if seen != len(want) {
			t.Fatalf("%s: scanned %d rows, vec0 has %d", table, seen, len(want))
		}
	}
}
