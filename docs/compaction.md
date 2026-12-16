# Compaction: reclaiming the space of deleted vectors

`local-rag compact` shrinks the database by rebuilding the vector tables from
their live rows. It re-embeds nothing and never calls Ollama: every rowid,
document id and vector byte is carried over unchanged.

## Why the database grows

Embeddings are stored in two sqlite-vec `vec0` virtual tables: `vec_documents`
(float vectors) and `vec_documents_bin` (their binary-quantized mirror, which
shares each row's rowid). A vec0 table stores vectors in *chunks* of 1,024
slots. Each chunk is one large blob in the `<table>_vector_chunks00` shadow
table, with a validity bitmap and a rowid array in `<table>_chunks`.

In the sqlite-vec version this project pins (v0.1.6):

- **DELETE frees nothing.** It clears the row's validity bit and its
  `_rowids` entry, but the vector bytes stay in the chunk.
- **Holes are reused only in the newest chunk.** An insert looks for a free
  slot in the newest chunk alone, so a slot freed in an older chunk is never
  used again.
- **Empty chunks are never removed.**
- **There is no optimize or vacuum command, and no `ALTER TABLE ... RENAME`.**

Every re-index of a changed file deletes its old chunks' vectors and appends
new ones, so the dead space only ever grows. `VACUUM` cannot help on its own:
the dead slots sit inside live pages (the chunk blobs), not on the freelist.

How much space is dead can be measured without reading a single vector:

| Figure | Source |
|---|---|
| Live rows | `COUNT(*)` of `<table>_rowids` |
| Allocated slots | `SUM(size)` of `<table>_chunks` |
| Slot size | length of one chunk blob ÷ chunk size |

`local-rag status` shows these figures, and so does `local-rag compact --dry-run`.

On a real database measured during development, these counts showed a typical
long-running installation:

- 1.27 M live vectors sat in 4.64 M allocated slots, so 73% of the slots were
  dead.
- The vector table alone was 18 GB of a 23 GB file.
- The estimated size after compaction was about 8.7 GB.

## What compaction does

Everything up to and including the swap is one write transaction
(`BEGIN IMMEDIATE`) on the original file. The rows are staged in a scratch
database attached next to it (`<db>.compact-stage`).

1. **Preflight**
   - Take the exclusive compaction lock (see Concurrency).
   - Delete any stage file left by an interrupted run.
   - Measure the dead space.
   - Check free disk space.
   - Read the exact `CREATE VIRTUAL TABLE` statements from `sqlite_master`, so
     the rebuilt tables are identical to the originals whatever the config says.
2. **Stage.** Copy every live row of both tables into the stage, with its
   rowid and document id.
3. **Verify the stage against the originals.**
   - A full order-independent checksum over (rowid, document id, vector bytes)
     of every row.
   - A byte-for-byte comparison of about 1,000 random rows plus the lowest and
     highest rowid, read through vec0's own read path.
4. **Swap**
   - `DROP` both tables. Their pages go to the freelist.
   - Recreate them under their real names from the saved definitions.
   - Copy the rows back from the stage.
   - Verify again (checksum and spot-check).
   - `COMMIT`.
5. Detach and delete the stage, then checkpoint the WAL.
6. **`VACUUM`**, then checkpoint again. Now the file shrinks.

Reads take a shortcut. Going through the vec0 interface costs about a third of
a millisecond per row: each row re-opens its chunk's multi-megabyte blob, and
SQLite reaches an offset inside a blob by walking its overflow-page chain from
the start. Over a million rows that adds up to hours. Compaction therefore reads
the live rows straight from the shadow tables, one whole chunk at a time.

Writes always go through vec0's own `INSERT`. Two checks guard against
misreading the layout:

- The positions a scan finds must match vec0's own `_rowids` index exactly,
  row for row, chunk and slot.
- The spot-check compares the rows through vec0's official read path.

If the layout is not the one expected (a different sqlite-vec version), the run
stops before changing anything.

Measured on a synthetic 1.8 GB database (150,000 live vectors of 1,024
dimensions, 66% of slots dead), a full run took about 1 min 40 s and produced
a 666 MB file, against an estimate of 648 MB. Search results were identical
before and after.

On the real database described above (about 1.27 million live vectors), a
run from the GUI took 26 minutes and shrank the file from 21.4 GB to 8.1 GB,
leaving no dead slots. A clean `PRAGMA integrity_check` followed, and six
searches captured during the run returned identical results afterwards. The
first progress line took about five minutes to appear: the oldest chunks are
almost entirely dead, so reading them takes time but yields few rows.

## Safety

The goal is that nobody ever has to re-index because a compaction went wrong.

| Interrupted during | State afterwards |
|---|---|
| Preflight | Nothing changed. |
| Stage, verify, swap | Nothing was committed. WAL recovery discards the uncommitted frames on the next open, so the original tables are intact. The next run deletes the leftover stage file. |
| `COMMIT` | WAL commits are atomic: the database has either the old tables or the new ones. |
| `VACUUM` | VACUUM is atomic too. The vectors are already compacted, and the next run sees a large freelist and only vacuums. |

- **Disk full.** SQLite reports `SQLITE_FULL`, and the transaction rolls back.
  A free-space check refuses to start in the first place (see below).
- **Verification failure.** The transaction rolls back and the error says
  which table and check failed.
- **`Ctrl-C` on the CLI.** It cancels the run, and the transaction rolls back.

The tests cover each of these:

- An error injected after the stage, and after the swap, before commit.
- A real crash: the test binary re-executes itself and calls `os.Exit` inside
  the transaction. Afterwards the test checks `PRAGMA integrity_check`, every
  row, and a successful retry.
- The refusal on low disk space.

## Disk space

The two halves of the run never overlap: the stage is deleted and the WAL
truncated before VACUUM starts. The peak free space needed is therefore the
larger of these two:

- **Rebuild:** the live vectors twice, once in the stage file and once in the
  WAL.
- **VACUUM:** the compacted size twice, once in a temporary file and once in
  the WAL.

Both figures get a 10% margin. When SQLite's temporary directory (`SQLITE_TMPDIR`
or `TMPDIR`) is on another filesystem, each filesystem is checked for its own
share.

For the 23 GB database above this comes to about 19 GB free. `compact
--dry-run` prints the requirement next to what is available.

## Concurrency

**Searches keep working.** Readers in WAL mode are not blocked by the write
transaction or by VACUUM. A search sees the old tables until the swap commits
and the new ones after it, never a mixture. The MCP server opens a connection
per call, so nothing holds a stale handle.

**Index runs are refused.** Every path that writes — the CLI `index`, `prune`,
`graph rebuild` and `collections delete` commands, the GUI's index actions and
auto-reindex, and the MCP `rag_index` and `rag_prune` tools — takes a shared
`flock` on `<db>.lock`. Compaction takes it exclusively. Both sides fail fast:

- An index run started during a compaction stops with "a database compaction
  is in progress".
- A compaction started during an index run stops with "an index run is in
  progress".

Index runs still coexist with each other, exactly as before. The lock is a
kernel lock on a separate file, so it works across processes and is released
if its holder dies. Any other write, such as `collections paths update`, waits
for SQLite's busy timeout and then fails with "database is locked".

The auto-reindex timer simply skips a tick that collides with a compaction.

## Running it

```bash
local-rag compact --dry-run   # figures only, changes nothing
local-rag compact             # asks for confirmation; -y skips it
local-rag status              # includes a "Vectors" line with the dead share
```

In the menu bar app, use **Index → Compact Database...**. Progress and the size
before and after appear in **View Logs...**, and a notification reports the
result.

### Automatic compaction

Compaction rewrites the whole file, so the GUI timer never runs it blindly.
When `gui.auto_compact` is on, the timer measures the dead space ten minutes
after the app starts and then once every `auto_compact_check_interval_minutes`.
The first check does not wait a full interval, because the app restarts with
every login and a machine rebooted daily would never reach it. It compacts
only when all of these hold:

- the dead share of vector slots is at least `auto_compact_min_dead_percent`;
- the estimated saving is at least `auto_compact_min_reclaim_mb`;
- there is enough free disk space;
- no index run is in progress.

| Key | Default | Why |
|---|---|---|
| `gui.auto_compact` | `false` | Opt-in: a heavy run, and a full replica re-send (below). |
| `gui.auto_compact_check_interval_minutes` | `1440` | Daily. Dead space accumulates slowly. |
| `gui.auto_compact_min_dead_percent` | `50` | Only when at least half the slots are dead. |
| `gui.auto_compact_min_reclaim_mb` | `2048` | Keeps a small database with a high dead share from triggering a run. |

All four can be edited under **Settings → MCP & Scheduling → Compaction**.

## Replicas

A compacted file is laid out completely differently from the original. A page
replicator such as `sqlite3_rsync` therefore re-sends most pages on its first
run after a compaction, roughly the whole compacted file once. Later syncs are
incremental again.

The lock file `<db>.lock` is an empty marker. It needs no copying.
