package search

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sebastianhutter/local-rag-go/internal/config"
	"github.com/sebastianhutter/local-rag-go/internal/db"
	"github.com/sebastianhutter/local-rag-go/internal/embeddings"
)

// Compaction must not change what a search returns: same documents, same
// order, same scores.
func TestSearchUnchangedByCompaction(t *testing.T) {
	const dims, files, chunks = 32, 300, 10
	dbPath := filepath.Join(t.TempDir(), "rag.db")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.InitSchema(conn, dims); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO collections (id, name, collection_type) VALUES (1, 'notes', 'project')`); err != nil {
		t.Fatal(err)
	}

	words := []string{"deployment", "invoice", "kubernetes", "backup", "terraform", "meeting", "budget", "migration"}
	rng := rand.New(rand.NewSource(7))
	randVec := func() []float32 {
		v := make([]float32, dims)
		for i := range v {
			v[i] = rng.Float32()*2 - 1
		}
		return v
	}
	for f := 1; f <= files; f++ {
		if _, err := conn.Exec(`INSERT INTO sources (id, collection_id, source_type, source_path) VALUES (?, 1, 'markdown', ?)`,
			f, fmt.Sprintf("/vault/note-%d.md", f)); err != nil {
			t.Fatal(err)
		}
		for c := 0; c < chunks; c++ {
			res, err := conn.Exec(`INSERT INTO documents (source_id, collection_id, chunk_index, title, content) VALUES (?, 1, ?, ?, ?)`,
				f, c, fmt.Sprintf("note %d", f), fmt.Sprintf("%s and %s, part %d", words[(f+c)%len(words)], words[(f*3+c)%len(words)], c))
			if err != nil {
				t.Fatal(err)
			}
			id, _ := res.LastInsertId()
			if err := db.InsertEmbedding(conn, id, embeddings.SerializeFloat32(randVec())); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Drop two thirds of the files, as deletes and re-index runs do.
	var gone []int64
	for f := int64(1); f <= files; f++ {
		if f%3 != 0 {
			gone = append(gone, f)
		}
	}
	if err := db.PruneSources(conn, gone); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{SearchDefaults: config.SearchDefaults{TopK: 10, RRFK: 60, VectorWeight: 0.7, FTSWeight: 0.3}}
	queries := make([][]float32, 6)
	for i := range queries {
		queries[i] = randVec()
	}
	run := func() [][]SearchResult {
		var out [][]SearchResult
		for i, q := range queries {
			r, err := Search(conn, q, words[i], 10, &Filters{}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if len(r) == 0 {
				t.Fatalf("query %d returned nothing", i)
			}
			out = append(out, r)
		}
		return out
	}
	before := run()

	res, err := db.Compact(context.Background(), dbPath, db.CompactOptions{
		FreeSpace: func(string) (int64, error) { return math.MaxInt64 / 2, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.VectorsRebuilt {
		t.Fatal("expected a rebuild")
	}
	after := run()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("search results changed by compaction:\nbefore %+v\nafter  %+v", before, after)
	}
}
