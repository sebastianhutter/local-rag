package gui

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/sebastianhutter/local-rag-go/internal/config"
	"github.com/sebastianhutter/local-rag-go/internal/db"
	"github.com/sebastianhutter/local-rag-go/internal/graph"
	"github.com/sebastianhutter/local-rag-go/internal/indexer"
	localMCP "github.com/sebastianhutter/local-rag-go/internal/mcp"
)

// ---------------------------------------------------------------------------
// MCPService — in-process Streamable HTTP server
// ---------------------------------------------------------------------------

// MCPService manages an in-process MCP Streamable HTTP server.
type MCPService struct {
	mu         sync.Mutex
	running    bool
	port       int
	httpServer *http.Server
}

// Start creates the MCP server and serves it over Streamable HTTP on the given port.
func (s *MCPService) Start(port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return fmt.Errorf("MCP server already running on port %d", s.port)
	}

	// Check port availability.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("port %d unavailable: %w", port, err)
	}
	ln.Close()

	httpServer := localMCP.NewHTTPServer(localMCP.CreateServer(), port)
	slog.Info("starting MCP server (Streamable HTTP)", "url", "http://"+httpServer.Addr+localMCP.EndpointPath)

	s.httpServer = httpServer
	s.port = port
	s.running = true

	go func() {
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("MCP HTTP server stopped", "err", err)
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}
	}()

	return nil
}

// Stop shuts down the HTTP server with a 5-second timeout.
func (s *MCPService) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return
	}

	slog.Info("stopping MCP server")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if s.httpServer != nil {
		if err := s.httpServer.Shutdown(ctx); err != nil {
			slog.Error("MCP shutdown error", "err", err)
		}
		s.httpServer = nil
	}

	s.running = false
	slog.Info("MCP server stopped")
}

// IsRunning returns whether the MCP server is running.
func (s *MCPService) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Port returns the port the MCP server is running on.
func (s *MCPService) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
}

// ---------------------------------------------------------------------------
// IndexingService
// ---------------------------------------------------------------------------

// IndexingService manages background indexing operations.
type IndexingService struct {
	mu             sync.Mutex
	running        bool
	currentLabel   string
	lastCompletion time.Time
}

// IsRunning returns whether an indexing operation is in progress.
func (s *IndexingService) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// CurrentLabel returns the label of the currently running indexer.
func (s *IndexingService) CurrentLabel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentLabel
}

// LastCompletion returns when the last indexing run completed.
func (s *IndexingService) LastCompletion() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastCompletion
}

func (s *IndexingService) setRunning(label string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return false
	}
	s.running = true
	s.currentLabel = label
	return true
}

func (s *IndexingService) setDone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	s.currentLabel = ""
	s.lastCompletion = time.Now()
}

// IndexAll runs all enabled indexers sequentially. Caller should run in a goroutine.
func (s *IndexingService) IndexAll(cfg *config.Config, onComplete func(error)) {
	if !s.setRunning("all") {
		if onComplete != nil {
			onComplete(fmt.Errorf("indexing already in progress"))
		}
		return
	}
	var runErr error
	defer func() {
		s.setDone()
		if onComplete != nil {
			onComplete(runErr)
		}
	}()

	lock, err := db.LockForWrite(cfg.ExpandedDBPath())
	if err != nil {
		slog.Info("indexAll: not started", "reason", err)
		runErr = err
		return
	}
	defer lock.Release()

	conn, err := openDB(cfg)
	if err != nil {
		slog.Error("indexAll: open DB failed", "err", err)
		return
	}
	defer conn.Close()

	// Auto-prune obsidian and code collections before indexing
	s.setLabel("pruning")
	indexer.PruneCollection(conn, cfg, "obsidian")
	for groupName := range cfg.Repositories {
		if cfg.IsCollectionEnabled(groupName) {
			indexer.PruneCollection(conn, cfg, groupName)
		}
	}

	collections := []struct {
		label string
		run   func()
	}{
		{"obsidian", func() {
			if cfg.IsCollectionEnabled("obsidian") && len(cfg.ObsidianVaults) > 0 {
				s.setLabel("obsidian")
				indexer.IndexObsidian(conn, cfg, false, nil)
			}
		}},
		{"email", func() {
			if cfg.IsCollectionEnabled("email") {
				s.setLabel("email")
				indexer.IndexEmails(conn, cfg, false, nil)
			}
		}},
		{"calibre", func() {
			if cfg.IsCollectionEnabled("calibre") && len(cfg.CalibreLibraries) > 0 {
				s.setLabel("calibre")
				indexer.IndexCalibre(conn, cfg, false, nil)
			}
		}},
		{"rss", func() {
			if cfg.IsCollectionEnabled("rss") {
				s.setLabel("rss")
				indexer.IndexRSS(conn, cfg, false, nil)
			}
		}},
	}

	for _, c := range collections {
		c.run()
	}

	// Code repositories.
	for groupName, configPaths := range cfg.Repositories {
		if !cfg.IsCollectionEnabled(groupName) {
			continue
		}
		repos := indexer.ResolveRepoPaths(configPaths)
		for _, repoPath := range repos {
			s.setLabel(groupName)
			indexer.IndexGitRepo(conn, cfg, repoPath, groupName, false, true, nil)
		}
	}

	// Project collections from config.
	for projectName, paths := range cfg.Projects {
		if !cfg.IsCollectionEnabled(projectName) {
			continue
		}
		s.setLabel(projectName)
		indexer.IndexProject(conn, cfg, projectName, paths, false, nil)
	}

	rebuildGraph(conn, cfg, s)
}

// rebuildGraph refreshes the relation graph after indexing. Failure is logged,
// not surfaced: indexing succeeded, and the previous graph is left intact.
func rebuildGraph(conn *sql.DB, cfg *config.Config, s *IndexingService) {
	if s != nil {
		s.setLabel("relation graph")
	}
	stats, err := graph.Rebuild(conn, graph.RebuildOptions{
		MentionExcludeSenders:  cfg.Graph.MentionExcludeSenders,
		TerraformRegistryPaths: cfg.Graph.TerraformRegistryPaths,
		VaultRoots:             cfg.ObsidianVaults,
	})
	if err != nil {
		slog.Warn("graph rebuild failed; the stored graph is unchanged", "err", err)
		return
	}
	slog.Info("graph rebuilt", "edges", stats.Total(), "elapsed", stats.Elapsed)
}

// IndexCollection runs a single collection's indexer. Caller should run in a goroutine.
func (s *IndexingService) IndexCollection(name string, cfg *config.Config, onComplete func(error)) {
	if !s.setRunning(name) {
		if onComplete != nil {
			onComplete(fmt.Errorf("indexing already in progress"))
		}
		return
	}
	var runErr error
	defer func() {
		s.setDone()
		if onComplete != nil {
			onComplete(runErr)
		}
	}()

	lock, err := db.LockForWrite(cfg.ExpandedDBPath())
	if err != nil {
		slog.Info("indexCollection: not started", "collection", name, "reason", err)
		runErr = err
		return
	}
	defer lock.Release()

	conn, err := openDB(cfg)
	if err != nil {
		slog.Error("indexCollection: open DB failed", "err", err)
		return
	}
	defer conn.Close()

	// Deferred rather than called at the end: the switch below returns early
	// for repository and project collections, and a graph left stale by one of
	// those paths is exactly the bug this is here to prevent. Registered after
	// conn.Close so it still runs first.
	defer rebuildGraph(conn, cfg, s)

	// Auto-prune for obsidian, code, and project collections
	if name == "obsidian" {
		indexer.PruneCollection(conn, cfg, name)
	} else if _, isCode := cfg.Repositories[name]; isCode {
		indexer.PruneCollection(conn, cfg, name)
	} else if _, isProject := cfg.Projects[name]; isProject {
		indexer.PruneCollection(conn, cfg, name)
	}

	switch name {
	case "obsidian":
		indexer.IndexObsidian(conn, cfg, false, nil)
	case "email":
		indexer.IndexEmails(conn, cfg, false, nil)
	case "calibre":
		indexer.IndexCalibre(conn, cfg, false, nil)
	case "rss":
		indexer.IndexRSS(conn, cfg, false, nil)
	default:
		// Check if it's a repository collection.
		if configPaths, ok := cfg.Repositories[name]; ok {
			repos := indexer.ResolveRepoPaths(configPaths)
			for _, repoPath := range repos {
				indexer.IndexGitRepo(conn, cfg, repoPath, name, false, true, nil)
			}
			return
		}
		// Check if it's a project.
		if paths, ok := cfg.Projects[name]; ok {
			indexer.IndexProject(conn, cfg, name, paths, false, nil)
			return
		}
	}
}

// Compact reclaims the dead vector space in the database (see db.Compact).
// It shares the indexing service's running flag, so the Index menu is
// disabled and no auto-reindex starts in this process while it runs; the
// database lock keeps other processes' index runs out. Progress and the
// before/after sizes go to the log. Caller should run in a goroutine.
func (s *IndexingService) Compact(cfg *config.Config, onComplete func(*db.CompactResult, error)) {
	if !s.setRunning("compacting") {
		if onComplete != nil {
			onComplete(nil, fmt.Errorf("indexing already in progress"))
		}
		return
	}
	var (
		res    *db.CompactResult
		runErr error
	)
	defer func() {
		s.setDone()
		if onComplete != nil {
			onComplete(res, runErr)
		}
	}()

	dbPath := cfg.ExpandedDBPath()
	slog.Info("compaction started", "db", dbPath, "size", db.FormatBytes(fileSize(dbPath)))
	lastPhase := ""
	res, runErr = db.Compact(context.Background(), dbPath, db.CompactOptions{
		Progress: func(phase string, done, total int64) {
			s.setLabel("compacting: " + phase)
			// One line per phase plus every 100k rows keeps the log readable
			// on a database with a million vectors.
			if phase != lastPhase || (done > 0 && done%100000 == 0) {
				slog.Info("compaction progress", "phase", phase, "rows", done, "of", total)
				lastPhase = phase
			}
		},
	})
	if runErr != nil {
		slog.Error("compaction failed; the database is unchanged unless the log says the vectors were rebuilt", "err", runErr)
		return
	}
	logCompactResult(res)
}

// logCompactResult writes a finished compaction's summary to the log.
func logCompactResult(res *db.CompactResult) {
	if !res.Vacuumed {
		slog.Info("compaction: nothing to reclaim",
			"live_vectors", res.Before.LiveRows, "allocated_slots", res.Before.AllocatedSlots)
		return
	}
	slog.Info("compaction finished",
		"before", db.FormatBytes(res.Before.FileBytes),
		"after", db.FormatBytes(res.After.FileBytes),
		"reclaimed", db.FormatBytes(res.Before.FileBytes-res.After.FileBytes),
		"vectors_rebuilt", res.VectorsRebuilt,
		"elapsed", res.Elapsed.Round(time.Second))
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func (s *IndexingService) setLabel(label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.currentLabel = label
}

// ---------------------------------------------------------------------------
// StatusService
// ---------------------------------------------------------------------------

// Overview holds summary statistics.
type Overview struct {
	CollectionCount int
	ChunkCount      int
	DBSizeMB        float64
	LastIndexed     string
	OllamaOnline    bool
}

// CollectionInfo holds per-collection stats.
type CollectionInfo struct {
	Name        string
	Type        string
	ChunkCount  int
	LastIndexed string
	Enabled     bool
}

// StatusService queries DB stats.
type StatusService struct{}

// GetOverview returns summary statistics.
func (s *StatusService) GetOverview(cfg *config.Config) Overview {
	ov := Overview{}
	dbPath := cfg.ExpandedDBPath()

	info, err := os.Stat(dbPath)
	if err != nil {
		return ov
	}
	ov.DBSizeMB = float64(info.Size()) / (1024 * 1024)

	conn, err := db.Open(dbPath)
	if err != nil {
		return ov
	}
	defer conn.Close()

	conn.QueryRow("SELECT COUNT(*) FROM collections").Scan(&ov.CollectionCount)
	conn.QueryRow("SELECT COUNT(*) FROM documents").Scan(&ov.ChunkCount)

	var lastIndexed sql.NullString
	conn.QueryRow("SELECT MAX(last_indexed_at) FROM sources").Scan(&lastIndexed)
	if lastIndexed.Valid {
		ov.LastIndexed = lastIndexed.String
	}

	return ov
}

// GetCollections returns per-collection stats.
func (s *StatusService) GetCollections(cfg *config.Config) []CollectionInfo {
	conn, err := db.Open(cfg.ExpandedDBPath())
	if err != nil {
		return nil
	}
	defer conn.Close()

	rows, err := conn.Query(`
		SELECT c.name, c.collection_type,
		       (SELECT COUNT(*) FROM documents d WHERE d.collection_id = c.id),
		       COALESCE((SELECT MAX(last_indexed_at) FROM sources s WHERE s.collection_id = c.id), '')
		FROM collections c ORDER BY c.name
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var collections []CollectionInfo
	for rows.Next() {
		var ci CollectionInfo
		rows.Scan(&ci.Name, &ci.Type, &ci.ChunkCount, &ci.LastIndexed)
		ci.Enabled = cfg.IsCollectionEnabled(ci.Name)
		collections = append(collections, ci)
	}
	return collections
}

// CheckOllama returns true if the Ollama API is reachable.
func (s *StatusService) CheckOllama() bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:11434/api/tags")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func openDB(cfg *config.Config) (*sql.DB, error) {
	conn, err := db.Open(cfg.ExpandedDBPath())
	if err != nil {
		return nil, err
	}
	if err := db.InitSchema(conn, cfg.EmbeddingDimensions); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
