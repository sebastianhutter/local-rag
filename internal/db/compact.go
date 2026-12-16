package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Compaction reclaims the space of deleted vectors.
//
// sqlite-vec's vec0 tables (v0.1.6) never give storage back: a DELETE clears
// the row's validity bit and its _rowids entry but leaves the vector bytes in
// their chunk, only the newest chunk is searched for a free slot, and an empty
// chunk is never removed. Every re-embed of a changed file therefore leaks its
// old vectors' space for good. vec0 has no optimize command and no xRename, so
// the only remedy is to copy the live rows out, drop the table, recreate it
// under its real name and copy them back -- followed by VACUUM, since the
// dropped pages only reach the freelist.
//
// All of it happens in one write transaction on the original file, with the
// copy staged in an attached scratch database. Nothing is committed to the
// main database until both tables have been rebuilt and verified, so an
// interruption at any point before COMMIT leaves the original intact (WAL
// recovery discards uncommitted frames), and VACUUM is atomic on its own.
// Rowids and document ids are preserved exactly: vec_documents_bin shares its
// rowids with vec_documents and search relies on that pairing.

// vecTables are the vec0 tables compaction rebuilds, in copy order.
var vecTables = []string{"vec_documents", "vec_documents_bin"}

// spotCheckRows is how many random rows are compared byte for byte on top of
// the full checksum.
const spotCheckRows = 1000

// progressEvery is how many rows pass between progress callbacks.
const progressEvery = 10000

// ErrInsufficientSpace is returned when there is not enough free disk space
// to compact safely.
var ErrInsufficientSpace = errors.New("not enough free disk space to compact")

// CompactionStats describes how much of the vector storage is dead space.
// Everything here is cheap to compute: it reads row counts and chunk sizes
// from vec0's shadow tables, never the vectors themselves.
type CompactionStats struct {
	// FileBytes is the size of the main database file (not the WAL).
	FileBytes int64
	// PageSize and FreelistPages come from the SQLite header.
	PageSize      int64
	FreelistPages int64
	// LiveRows is the number of stored embeddings.
	LiveRows int64
	// AllocatedSlots is the number of vector slots vec_documents has
	// allocated, live or dead.
	AllocatedSlots int64
	// DeadSlots is the number of slots a rebuild would free: allocated slots
	// minus the slots the live rows need when packed into whole chunks.
	DeadSlots int64
	// ChunkSize is vec0's slots per chunk.
	ChunkSize int64
	// SlotBytes is the storage of one slot across both vector tables
	// (float vector + binary vector + metadata).
	SlotBytes int64
	// LiveVectorBytes is what the live rows occupy across both tables.
	LiveVectorBytes int64
	// EstReclaimBytes is what compaction is expected to free: dead slots
	// plus pages already on the freelist.
	EstReclaimBytes int64
	// EstAfterBytes is the expected file size after compaction.
	EstAfterBytes int64
}

// DeadShare is the fraction of allocated slots that a rebuild would free.
func (s CompactionStats) DeadShare() float64 {
	if s.AllocatedSlots == 0 {
		return 0
	}
	return float64(s.DeadSlots) / float64(s.AllocatedSlots)
}

// NeedsRebuild reports whether rebuilding the vector tables would free at
// least one chunk. A table always ends in a partly filled chunk, so a handful
// of unused slots is not dead space.
func (s CompactionStats) NeedsRebuild() bool {
	return s.DeadSlots > 0
}

// NeedsVacuum reports whether there is anything for compaction to do at all.
func (s CompactionStats) NeedsVacuum() bool {
	return s.NeedsRebuild() || s.FreelistPages > 0
}

// GetCompactionStats measures the dead space in the vector tables of the
// database at dbPath, reached through conn.
func GetCompactionStats(conn *sql.DB, dbPath string) (CompactionStats, error) {
	var st CompactionStats
	info, err := os.Stat(dbPath)
	if err != nil {
		return st, fmt.Errorf("stat database: %w", err)
	}
	st.FileBytes = info.Size()
	if err := conn.QueryRow("PRAGMA page_size").Scan(&st.PageSize); err != nil {
		return st, fmt.Errorf("page size: %w", err)
	}
	if err := conn.QueryRow("PRAGMA freelist_count").Scan(&st.FreelistPages); err != nil {
		return st, fmt.Errorf("freelist count: %w", err)
	}

	for i, table := range vecTables {
		ts, err := vecTableStats(conn, table)
		if err != nil {
			return st, err
		}
		st.SlotBytes += ts.slotBytes
		st.LiveVectorBytes += ts.live * ts.slotBytes
		dead := ts.allocated - roundUp(ts.live, ts.chunkSize)
		if dead < 0 {
			dead = 0
		}
		st.EstReclaimBytes += dead * ts.slotBytes
		if i == 0 {
			// The float table is the one users care about and the one that
			// dominates the file; report its counts.
			st.LiveRows = ts.live
			st.AllocatedSlots = ts.allocated
			st.DeadSlots = dead
			st.ChunkSize = ts.chunkSize
		}
	}
	st.EstReclaimBytes += st.FreelistPages * st.PageSize
	st.EstAfterBytes = st.FileBytes - st.EstReclaimBytes
	if st.EstAfterBytes < 0 {
		st.EstAfterBytes = 0
	}
	return st, nil
}

type vecStats struct {
	live, allocated, chunkSize, slotBytes int64
}

// vecTableStats reads one vec0 table's shadow tables. Slot size is measured
// from the stored blobs rather than derived from the declared dimensions, so
// it is right whatever the column types are.
func vecTableStats(conn *sql.DB, table string) (vecStats, error) {
	var ts vecStats
	if err := conn.QueryRow(`SELECT COUNT(*) FROM "` + table + `_rowids"`).Scan(&ts.live); err != nil {
		return ts, fmt.Errorf("count %s rows: %w", table, err)
	}
	var alloc, size sql.NullInt64
	if err := conn.QueryRow(`SELECT SUM(size), MAX(size) FROM "`+table+`_chunks"`).Scan(&alloc, &size); err != nil {
		return ts, fmt.Errorf("count %s slots: %w", table, err)
	}
	ts.allocated = alloc.Int64
	ts.chunkSize = size.Int64
	if ts.chunkSize == 0 {
		return ts, nil // empty table: nothing allocated
	}
	for _, shadow := range []struct{ name, col string }{
		{table + "_vector_chunks00", "vectors"},
		{table + "_metadatachunks00", "data"},
	} {
		var n sql.NullInt64
		err := conn.QueryRow(`SELECT length(` + shadow.col + `) FROM "` + shadow.name + `" LIMIT 1`).Scan(&n)
		if err != nil && err != sql.ErrNoRows {
			// A table without a metadata column has no metadatachunks table.
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return ts, fmt.Errorf("measure %s: %w", shadow.name, err)
		}
		ts.slotBytes += n.Int64 / ts.chunkSize
	}
	return ts, nil
}

func roundUp(n, to int64) int64 {
	if to <= 0 {
		return n
	}
	return (n + to - 1) / to * to
}

// SpaceRequirement is the free disk space compaction needs, per filesystem.
type SpaceRequirement struct {
	// DBDir is the database's directory; DBBytes the space needed there.
	DBDir   string
	DBBytes int64
	// TempDir is where SQLite writes VACUUM's temporary copy; TempBytes the
	// space needed there. When it shares the database's filesystem, its
	// share is already counted in DBBytes and TempBytes is zero.
	TempDir   string
	TempBytes int64
}

// spaceMargin is added on top of every estimate.
const spaceMargin = 1.1

// RequiredSpace estimates the peak free space compaction needs.
//
// The rebuild writes the live vectors twice before COMMIT: once into the
// stage file and once into the WAL. VACUUM then writes the compacted database
// twice: into a temporary file and, in WAL mode, back through the WAL. The
// phases do not overlap (the stage is deleted and the WAL truncated in
// between), so the peak is the larger of the two.
func RequiredSpace(st CompactionStats, dbPath string) SpaceRequirement {
	req := SpaceRequirement{DBDir: filepath.Dir(dbPath), TempDir: sqliteTempDir()}
	rebuild := int64(0)
	if st.NeedsRebuild() {
		rebuild = 2 * st.LiveVectorBytes
	}
	vacuumWAL := st.EstAfterBytes
	vacuumTemp := st.EstAfterBytes
	if sameFilesystem(req.DBDir, req.TempDir) {
		req.DBBytes = max64(rebuild, vacuumWAL+vacuumTemp)
	} else {
		req.DBBytes = max64(rebuild, vacuumWAL)
		req.TempBytes = int64(float64(vacuumTemp) * spaceMargin)
	}
	req.DBBytes = int64(float64(req.DBBytes) * spaceMargin)
	return req
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// sqliteTempDir mirrors SQLite's unix temp directory search order.
func sqliteTempDir() string {
	for _, env := range []string{"SQLITE_TMPDIR", "TMPDIR"} {
		if d := os.Getenv(env); d != "" {
			return d
		}
	}
	for _, d := range []string{"/var/tmp", "/usr/tmp", "/tmp"} {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			return d
		}
	}
	return "."
}

func sameFilesystem(a, b string) bool {
	var sa, sb syscall.Stat_t
	if syscall.Stat(a, &sa) != nil || syscall.Stat(b, &sb) != nil {
		return true // unknown: assume the worst case, one filesystem
	}
	return sa.Dev == sb.Dev
}

// FreeSpace returns the bytes available to an unprivileged user on the
// filesystem holding path.
func FreeSpace(path string) (int64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return int64(fs.Bavail) * int64(fs.Bsize), nil
}

// CheckSpace compares a requirement with the free space reported by free
// (FreeSpace when nil), returning an ErrInsufficientSpace error that says
// how much is missing.
func CheckSpace(req SpaceRequirement, free func(string) (int64, error)) error {
	if free == nil {
		free = FreeSpace
	}
	check := func(dir string, need int64) error {
		if need <= 0 {
			return nil
		}
		have, err := free(dir)
		if err != nil {
			return err
		}
		if have < need {
			return fmt.Errorf("%w: %s needs %s free, %s available",
				ErrInsufficientSpace, dir, FormatBytes(need), FormatBytes(have))
		}
		return nil
	}
	if err := check(req.DBDir, req.DBBytes); err != nil {
		return err
	}
	return check(req.TempDir, req.TempBytes)
}

// FormatBytes renders a byte count for people.
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// CompactProgress reports progress through a compaction. done and total are
// rows for the copy and verify phases and zero for phases without a count.
type CompactProgress func(phase string, done, total int64)

// CompactOptions configures Compact.
type CompactOptions struct {
	// Progress, when set, is called as the run advances.
	Progress CompactProgress
	// FreeSpace overrides the free-space probe (tests).
	FreeSpace func(path string) (int64, error)

	hooks compactHooks
}

// compactHooks let tests interrupt a run at the points that matter.
type compactHooks struct {
	afterBegin   func(ctx context.Context, c *sql.Conn) error
	afterStage   func() error
	beforeCommit func() error
}

// CompactResult reports what a compaction did.
type CompactResult struct {
	Before, After  CompactionStats
	VectorsRebuilt bool
	Vacuumed       bool
	Elapsed        time.Duration
}

// StagePath is the scratch database a compaction stages vectors in.
func StagePath(dbPath string) string { return dbPath + ".compact-stage" }

// Compact reclaims dead vector space in the database at dbPath without
// re-embedding anything. It takes the exclusive compaction lock (refusing
// with ErrIndexRunning while an index run holds the database), checks free
// disk space (refusing with ErrInsufficientSpace), rebuilds both vec0 tables
// when they hold dead slots, and VACUUMs.
//
// Searches keep working throughout: WAL readers see the old tables until the
// rebuild commits and the new ones after. Writers outside the lock protocol
// wait for the busy timeout and then fail with "database is locked".
func Compact(ctx context.Context, dbPath string, opts CompactOptions) (*CompactResult, error) {
	start := time.Now()
	progress := opts.Progress
	if progress == nil {
		progress = func(string, int64, int64) {}
	}

	lock, err := LockForCompaction(dbPath)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	// A stage file left behind can only come from an interrupted run, and
	// holds nothing that was ever committed to the database.
	removeStage(dbPath)

	conn, err := Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	res := &CompactResult{}
	res.Before, err = GetCompactionStats(conn, dbPath)
	if err != nil {
		return nil, err
	}
	if !res.Before.NeedsVacuum() {
		res.After = res.Before
		res.Elapsed = time.Since(start)
		return res, nil
	}

	if err := CheckSpace(RequiredSpace(res.Before, dbPath), opts.FreeSpace); err != nil {
		return nil, err
	}

	c, err := conn.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
		return nil, fmt.Errorf("set synchronous: %w", err)
	}

	if res.Before.NeedsRebuild() {
		if err := rebuildVectors(ctx, c, dbPath, res.Before.LiveRows, opts, progress); err != nil {
			return nil, err
		}
		res.VectorsRebuilt = true
	}

	progress("vacuum", 0, 0)
	slog.Info("compaction: vacuuming", "size", FormatBytes(fileSize(dbPath)))
	// Empty the WAL first: VACUUM writes the whole compacted file through it,
	// and the rebuild's frames would otherwise still be there.
	checkpoint(ctx, c)
	if _, err := c.ExecContext(ctx, "VACUUM"); err != nil {
		return nil, fmt.Errorf("vacuum: %w", err)
	}
	checkpoint(ctx, c)
	res.Vacuumed = true

	res.After, err = GetCompactionStats(conn, dbPath)
	if err != nil {
		return nil, err
	}
	res.Elapsed = time.Since(start)
	progress("done", 0, 0)
	return res, nil
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// checkpoint truncates the WAL, retrying briefly while readers hold old
// snapshots. A WAL that cannot be truncated is not an error -- the data is
// safe either way -- it only delays the file shrinking until the next
// checkpoint.
func checkpoint(ctx context.Context, c *sql.Conn) {
	for i := 0; i < 20; i++ {
		var busy, logFrames, done int
		if err := c.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &done); err != nil {
			slog.Warn("compaction: checkpoint failed", "err", err)
			return
		}
		if busy == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	slog.Warn("compaction: readers kept the WAL from being truncated; it shrinks at the next checkpoint")
}

func removeStage(dbPath string) {
	stage := StagePath(dbPath)
	for _, p := range []string{stage, stage + "-journal", stage + "-wal", stage + "-shm"} {
		_ = os.Remove(p)
	}
}

// rebuildVectors copies every live row of both vec0 tables into a stage
// database, verifies the copy, drops and recreates the tables, copies the rows
// back and verifies again -- all inside one transaction on main.
func rebuildVectors(ctx context.Context, c *sql.Conn, dbPath string, total int64, opts CompactOptions, progress CompactProgress) (err error) {
	ddl := make(map[string]string, len(vecTables))
	for _, t := range vecTables {
		var s string
		if err := c.QueryRowContext(ctx, "SELECT sql FROM main.sqlite_master WHERE name = ?", t).Scan(&s); err != nil {
			return fmt.Errorf("read %s definition: %w", t, err)
		}
		ddl[t] = s
	}

	stage := StagePath(dbPath)
	if _, err := c.ExecContext(ctx, "ATTACH DATABASE ? AS stage", stage); err != nil {
		return fmt.Errorf("attach stage: %w", err)
	}
	defer func() {
		_, _ = c.ExecContext(context.Background(), "DETACH DATABASE stage")
		removeStage(dbPath)
	}()
	// The stage is scratch: it is deleted whatever happens, so it needs no
	// journal and no fsync.
	for _, p := range []string{"PRAGMA stage.journal_mode = OFF", "PRAGMA stage.synchronous = OFF"} {
		if _, err := c.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("configure stage: %w", err)
		}
	}

	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = c.ExecContext(context.Background(), "ROLLBACK")
			slog.Warn("compaction: rolled back; the database is unchanged", "err", err)
		}
	}()
	if opts.hooks.afterBegin != nil {
		if err := opts.hooks.afterBegin(ctx, c); err != nil {
			return err
		}
	}

	// 1. Stage the live rows and verify the stage against the originals.
	sums := make(map[string]tableSum, len(vecTables))
	for _, t := range vecTables {
		stageDDL, err := retarget(ddl[t], t, "stage."+t)
		if err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, stageDDL); err != nil {
			return fmt.Errorf("create stage %s: %w", t, err)
		}
		phase := "stage " + t
		slog.Info("compaction: copying live vectors to stage", "table", t, "rows", total)
		src, err := copyRows(ctx, c, "main."+t, "stage."+t, total, phase, progress)
		if err != nil {
			return err
		}
		if err := verifyCopy(ctx, c, "main."+t, "stage."+t, src, total, progress); err != nil {
			return err
		}
		sums[t] = src
	}
	if opts.hooks.afterStage != nil {
		if err := opts.hooks.afterStage(); err != nil {
			return err
		}
	}

	// 2. Swap: drop the originals, recreate them under their own names from
	// their own definitions, and copy the rows back.
	for _, t := range vecTables {
		if _, err := c.ExecContext(ctx, "DROP TABLE main."+t); err != nil {
			return fmt.Errorf("drop %s: %w", t, err)
		}
		if _, err := c.ExecContext(ctx, ddl[t]); err != nil {
			return fmt.Errorf("recreate %s: %w", t, err)
		}
		slog.Info("compaction: rebuilding table", "table", t, "rows", total)
		got, err := copyRows(ctx, c, "stage."+t, "main."+t, total, "rebuild "+t, progress)
		if err != nil {
			return err
		}
		if got != sums[t] {
			return fmt.Errorf("rebuild of %s read %d rows (checksum %x) from stage, expected %d (%x)",
				t, got.rows, got.sum, sums[t].rows, sums[t].sum)
		}
		if err := verifyCopy(ctx, c, "stage."+t, "main."+t, got, total, progress); err != nil {
			return err
		}
	}

	if opts.hooks.beforeCommit != nil {
		if err := opts.hooks.beforeCommit(); err != nil {
			return err
		}
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true
	slog.Info("compaction: vector tables rebuilt", "rows", sums[vecTables[0]].rows)
	return nil
}

// retarget rewrites a CREATE VIRTUAL TABLE statement to create the same
// table under another (possibly schema-qualified) name.
func retarget(ddl, name, target string) (string, error) {
	i := strings.Index(strings.ToUpper(ddl), " USING ")
	if i < 0 || !strings.Contains(ddl[:i], name) {
		return "", fmt.Errorf("unexpected definition for %s: %q", name, ddl)
	}
	return "CREATE VIRTUAL TABLE " + target + ddl[i:], nil
}

// tableSum is an order-independent fingerprint of a vec0 table's contents:
// the row count and the wrapping sum of a hash over each row's rowid,
// document id and vector bytes. Two tables with equal sums hold the same rows.
type tableSum struct {
	rows int64
	sum  uint64
}

func rowHash(rowid, docID int64, emb []byte) uint64 {
	h := fnv.New64a()
	var b [16]byte
	binary.LittleEndian.PutUint64(b[:8], uint64(rowid))
	binary.LittleEndian.PutUint64(b[8:], uint64(docID))
	h.Write(b[:])
	h.Write(emb)
	return h.Sum64()
}

// Reading vec0 through its own virtual-table interface costs about a third
// of a millisecond per row: each row re-opens its chunk's multi-megabyte
// vector blob, and SQLite reaches an offset inside a blob by walking the
// overflow-page chain from its start. Over a million vectors that is hours.
// scanVec0 therefore reads the live rows straight from vec0's shadow tables,
// one whole chunk at a time -- a single sequential pass. Writes still go
// through vec0's INSERT, so only the read side depends on the storage layout,
// and every read is cross-checked: the positions found must match vec0's own
// _rowids index exactly (posSum), and sampled rows are compared byte for byte
// through vec0's official read path (spotCheck).
//
// Layout (sqlite-vec v0.1.6), per chunk of `size` slots:
//
//	<t>_chunks          chunk_id, size, validity (size/8 bytes, bit i = slot i
//	                    live, least significant bit first), rowids (size int64)
//	<t>_vector_chunks00 rowid = chunk_id, vectors (size equal-width vectors)
//	<t>_metadatachunks00 rowid = chunk_id, data (size int64: document_id)

// vecRow is one live row of a vec0 table.
type vecRow struct {
	rowid, docID int64
	emb          []byte
}

// scanVec0 calls fn for every live row of table (schema-qualified, e.g.
// "main.vec_documents"). The emb slice is only valid during the call. It
// returns the fingerprint of the rows and a checksum of their positions.
func scanVec0(ctx context.Context, c *sql.Conn, table string, total int64, phase string, progress CompactProgress, fn func(vecRow) error) (tableSum, uint64, error) {
	var ts tableSum
	var posSum uint64
	q := fmt.Sprintf(`SELECT c.chunk_id, c.size, c.validity, c.rowids, v.vectors, m.data
		FROM %s c
		JOIN %s v ON v.rowid = c.chunk_id
		JOIN %s m ON m.rowid = c.chunk_id
		ORDER BY c.chunk_id`,
		shadow(table, "_chunks"), shadow(table, "_vector_chunks00"), shadow(table, "_metadatachunks00"))
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return ts, 0, fmt.Errorf("read %s chunks: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var chunkID, size int64
		var validity, rowids, vectors, meta []byte
		if err := rows.Scan(&chunkID, &size, &validity, &rowids, &vectors, &meta); err != nil {
			return ts, 0, fmt.Errorf("scan %s chunk: %w", table, err)
		}
		if size <= 0 || size%8 != 0 || int64(len(validity)) != size/8 ||
			int64(len(rowids)) != size*8 || int64(len(meta)) != size*8 ||
			len(vectors) == 0 || int64(len(vectors))%size != 0 {
			return ts, 0, fmt.Errorf("%s chunk %d has an unexpected layout (size %d, validity %d, rowids %d, vectors %d, metadata %d bytes); "+
				"this sqlite-vec version is not supported by compaction", table, chunkID, size, len(validity), len(rowids), len(vectors), len(meta))
		}
		width := int64(len(vectors)) / size
		for i := int64(0); i < size; i++ {
			if validity[i/8]&(1<<(i%8)) == 0 {
				continue
			}
			r := vecRow{
				rowid: int64(binary.LittleEndian.Uint64(rowids[i*8:])),
				docID: int64(binary.LittleEndian.Uint64(meta[i*8:])),
				emb:   vectors[i*width : (i+1)*width],
			}
			if err := fn(r); err != nil {
				return ts, 0, err
			}
			ts.rows++
			ts.sum += rowHash(r.rowid, r.docID, r.emb)
			posSum += positionHash(r.rowid, chunkID, i)
			if ts.rows%progressEvery == 0 {
				progress(phase, ts.rows, total)
				if err := ctx.Err(); err != nil {
					return ts, 0, err
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return ts, 0, fmt.Errorf("read %s chunks: %w", table, err)
	}
	progress(phase, ts.rows, total)
	return ts, posSum, nil
}

func positionHash(rowid, chunkID, offset int64) uint64 {
	h := fnv.New64a()
	var b [24]byte
	binary.LittleEndian.PutUint64(b[:8], uint64(rowid))
	binary.LittleEndian.PutUint64(b[8:16], uint64(chunkID))
	binary.LittleEndian.PutUint64(b[16:], uint64(offset))
	h.Write(b[:])
	return h.Sum64()
}

// indexPositions returns the row count and position checksum of vec0's own
// rowid index, which scanVec0's result must match exactly: same rows, found
// in the same chunk and slot.
func indexPositions(ctx context.Context, c *sql.Conn, table string) (int64, uint64, error) {
	rows, err := c.QueryContext(ctx, "SELECT rowid, chunk_id, chunk_offset FROM "+shadow(table, "_rowids"))
	if err != nil {
		return 0, 0, fmt.Errorf("read %s index: %w", table, err)
	}
	defer rows.Close()
	var n int64
	var sum uint64
	for rows.Next() {
		var rowid, chunk, off int64
		if err := rows.Scan(&rowid, &chunk, &off); err != nil {
			return 0, 0, err
		}
		n++
		sum += positionHash(rowid, chunk, off)
	}
	return n, sum, rows.Err()
}

// readChecked scans a table and confirms the scan found exactly the rows
// vec0's index lists, where it lists them.
func readChecked(ctx context.Context, c *sql.Conn, table string, total int64, phase string, progress CompactProgress, fn func(vecRow) error) (tableSum, error) {
	ts, pos, err := scanVec0(ctx, c, table, total, phase, progress, fn)
	if err != nil {
		return ts, err
	}
	n, want, err := indexPositions(ctx, c, table)
	if err != nil {
		return ts, err
	}
	if n != ts.rows || pos != want {
		return ts, fmt.Errorf("%s: scan found %d rows that do not match its rowid index (%d rows)", table, ts.rows, n)
	}
	return ts, nil
}

// copyRows streams every live row of src into dst with its rowid and
// document id, returning the fingerprint of what was read.
func copyRows(ctx context.Context, c *sql.Conn, src, dst string, total int64, phase string, progress CompactProgress) (tableSum, error) {
	// The binary table must be fed a bit vector: a plain blob is taken for
	// a float vector of the wrong length.
	value := "?"
	if strings.HasSuffix(dst, "_bin") {
		value = "vec_bit(?)"
	}
	ins, err := c.PrepareContext(ctx, "INSERT INTO "+dst+"(rowid, embedding, document_id) VALUES (?, "+value+", ?)")
	if err != nil {
		return tableSum{}, fmt.Errorf("prepare insert into %s: %w", dst, err)
	}
	defer ins.Close()
	return readChecked(ctx, c, src, total, phase, progress, func(r vecRow) error {
		if _, err := ins.ExecContext(ctx, r.rowid, r.emb, r.docID); err != nil {
			return fmt.Errorf("insert into %s (rowid %d): %w", dst, r.rowid, err)
		}
		return nil
	})
}

// fingerprint reads a whole table independently of any copy.
func fingerprint(ctx context.Context, c *sql.Conn, table string, total int64, progress CompactProgress) (tableSum, error) {
	return readChecked(ctx, c, table, total, "verify "+table, progress, func(vecRow) error { return nil })
}

// verifyCopy checks dst against src: the stored row count, a full independent
// fingerprint of dst, and a byte-for-byte comparison of sampled rows.
func verifyCopy(ctx context.Context, c *sql.Conn, src, dst string, want tableSum, total int64, progress CompactProgress) error {
	var n int64
	if err := c.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+shadow(dst, "_rowids")).Scan(&n); err != nil {
		return fmt.Errorf("count %s: %w", dst, err)
	}
	if n != want.rows {
		return fmt.Errorf("verify %s: %d rows, expected %d", dst, n, want.rows)
	}
	t0 := time.Now()
	got, err := fingerprint(ctx, c, dst, total, progress)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("verify %s: checksum %x over %d rows, expected %x over %d",
			dst, got.sum, got.rows, want.sum, want.rows)
	}
	t1 := time.Now()
	err = spotCheck(ctx, c, src, dst)
	slog.Debug("compaction: verified", "table", dst, "checksum", t1.Sub(t0), "spot_check", time.Since(t1))
	return err
}

// shadow names a vec0 shadow table, keeping any schema qualifier outside the
// quotes: "stage.vec_documents" -> stage."vec_documents_rowids".
func shadow(table, suffix string) string {
	if i := strings.Index(table, "."); i >= 0 {
		return table[:i+1] + `"` + table[i+1:] + suffix + `"`
	}
	return `"` + table + suffix + `"`
}

// spotCheck compares sampled rows of src and dst byte for byte, including the
// lowest and highest rowid.
func spotCheck(ctx context.Context, c *sql.Conn, src, dst string) error {
	idx := shadow(src, "_rowids")
	rows, err := c.QueryContext(ctx, fmt.Sprintf(
		`SELECT rowid FROM (SELECT rowid FROM %[1]s ORDER BY random() LIMIT %[2]d)
		 UNION SELECT MIN(rowid) FROM %[1]s UNION SELECT MAX(rowid) FROM %[1]s`, idx, spotCheckRows))
	if err != nil {
		return fmt.Errorf("sample %s: %w", src, err)
	}
	var ids []int64
	for rows.Next() {
		var id sql.NullInt64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if id.Valid {
			ids = append(ids, id.Int64)
		}
	}
	rows.Close()

	read := func(table string, id int64) ([]byte, int64, error) {
		var emb []byte
		var doc int64
		err := c.QueryRowContext(ctx, "SELECT embedding, document_id FROM "+table+" WHERE rowid = ?", id).Scan(&emb, &doc)
		return emb, doc, err
	}
	for _, id := range ids {
		a, da, err := read(src, id)
		if err != nil {
			return fmt.Errorf("spot-check %s rowid %d: %w", src, id, err)
		}
		b, db, err := read(dst, id)
		if err != nil {
			return fmt.Errorf("spot-check %s rowid %d: %w", dst, id, err)
		}
		if da != db || !bytes.Equal(a, b) {
			return fmt.Errorf("spot-check: rowid %d differs between %s and %s", id, src, dst)
		}
	}
	return nil
}
