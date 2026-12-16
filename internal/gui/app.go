package gui

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/driver/desktop"

	"github.com/sebastianhutter/local-rag-go/internal/config"
	"github.com/sebastianhutter/local-rag-go/internal/db"
	"github.com/sebastianhutter/local-rag-go/internal/embeddings"
	"github.com/sebastianhutter/local-rag-go/internal/parser"
)

// App is the main GUI application.
type App struct {
	fyneApp fyne.App
	cfg     *config.Config
	cfgMu   sync.RWMutex

	mcpService      MCPService
	indexingService IndexingService
	statusService   StatusService

	// Cached status for menu display.
	statusMu    sync.Mutex
	statusLabel string

	// mcpStarting is true while the auto-start goroutine is in flight.
	mcpStarting bool

	// Window references (nil when not open).
	settingsWin fyne.Window

	// Log file path and handle for the file-based log.
	logPath string
	logFile *os.File

	// rebuildCh coalesces menu rebuild requests from any goroutine into a
	// single goroutine that actually calls SetSystemTrayMenu. This avoids
	// the concurrent-close panic inside fyne.io/systray.ResetMenu.
	rebuildCh chan struct{}

	// lastReindex tracks the last time a full reindex completed so both the
	// periodic timer and the wake handler respect the configured interval.
	lastReindexMu sync.Mutex
	lastReindex   time.Time

	// lastCompactCheck is when the auto-compaction timer last measured the
	// dead vector space. Zero means "never": the first check runs
	// compactStartupDelay after startup, later ones once per interval.
	lastCompactCheck time.Time

	// Shutdown signal.
	done chan struct{}
}

// Run is the main entry point for the GUI, called by the "gui" cobra command.
func Run() error {
	// Load config.
	cfg, err := config.Load("")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Prefer a configured remote embedding host when reachable (falls back to
	// local). Sets OLLAMA_HOST for the whole GUI process — indexing and MCP.
	embeddings.ResolveHost(cfg.EmbeddingHosts, cfg.EmbeddingModel)
	embeddings.SetBatchSize(cfg.EmbeddingBatchSize)
	embeddings.SetNumBatch(cfg.EmbeddingNumBatch)

	// Set up log file — truncate on startup so each session starts fresh.
	logPath := filepath.Join(config.DefaultConfigDir, "local-rag.log")
	var logWriter io.Writer = os.Stderr
	var logFile *os.File
	if f, err := os.Create(logPath); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not create log file %s: %v\n", logPath, err)
	} else {
		logFile = f
		logWriter = io.MultiWriter(os.Stderr, logFile)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: slog.LevelInfo})))

	a := &App{
		cfg:         cfg,
		logPath:     logPath,
		logFile:     logFile,
		statusLabel: "Loading...",
		rebuildCh:   make(chan struct{}, 1),
		done:        make(chan struct{}),
	}

	// Create Fyne app — this must be called on the main goroutine.
	a.fyneApp = app.New()
	a.fyneApp.SetIcon(appIcon())

	// Build initial system tray menu (safe — no concurrent callers yet).
	a.doRebuildMenu()

	// Start the single menu-rebuild goroutine. All future rebuilds go
	// through requestRebuild → rebuildCh → this goroutine.
	go a.menuRebuildLoop()

	// Start background timers.
	go a.statusTimer()
	go a.autoReindexTimer()
	go a.autoCompactTimer()

	// Auto-start MCP if configured.
	if cfg.GUI.AutoStartMCP {
		a.mcpStarting = true
		go func() {
			if err := a.mcpService.Start(cfg.GUI.MCPPort); err != nil {
				slog.Error("auto-start MCP failed", "err", err)
			}
			a.mcpStarting = false
			a.requestRebuild()
		}()
	}

	// Initial status update.
	go a.updateStatus()

	slog.Info("local-rag GUI started")

	// Run the Fyne event loop (blocks until quit).
	a.fyneApp.Run()

	// Cleanup.
	close(a.done)
	a.mcpService.Stop()
	parser.ClosePDFPool()
	slog.Info("local-rag GUI stopped")
	if a.logFile != nil {
		a.logFile.Close()
	}

	return nil
}

// requestRebuild asks the menu-rebuild goroutine to refresh the tray menu.
// Multiple rapid calls are coalesced into one rebuild.
func (a *App) requestRebuild() {
	select {
	case a.rebuildCh <- struct{}{}:
	default:
		// A rebuild is already pending — skip.
	}
}

// menuRebuildLoop drains rebuildCh and calls doRebuildMenu serially. It also
// adds a small debounce (50ms) so that bursts of requests collapse into one.
func (a *App) menuRebuildLoop() {
	for {
		select {
		case <-a.rebuildCh:
			// Debounce: wait briefly for more requests to coalesce.
			time.Sleep(50 * time.Millisecond)
			// Drain any extra signals that arrived during the debounce.
			for {
				select {
				case <-a.rebuildCh:
				default:
					goto drained
				}
			}
		drained:
			fyne.Do(func() {
				a.doRebuildMenu()
			})

		case <-a.done:
			return
		}
	}
}

// doRebuildMenu builds and sets the system tray menu. Must be called from
// a single goroutine (menuRebuildLoop) or before concurrency starts.
func (a *App) doRebuildMenu() {
	a.cfgMu.RLock()
	cfg := a.cfg
	a.cfgMu.RUnlock()

	menu := fyne.NewMenu("local-rag",
		a.mcpMenuItem(),
		a.statusMenuItem(),
	)

	// Index submenu.
	indexItems := []*fyne.MenuItem{
		{Label: "All Collections", Action: func() { a.triggerIndex("") }},
		fyne.NewMenuItemSeparator(),
	}

	// System collections.
	for _, name := range []string{"Obsidian", "Email", "Calibre", "RSS"} {
		n := name
		indexItems = append(indexItems, &fyne.MenuItem{
			Label:  n,
			Action: func() { a.triggerIndex(nameToCollectionKey(n)) },
		})
	}

	// Dynamic repository collections from config.
	if len(cfg.Repositories) > 0 {
		indexItems = append(indexItems, fyne.NewMenuItemSeparator())
		for repoName := range cfg.Repositories {
			gn := repoName
			indexItems = append(indexItems, &fyne.MenuItem{
				Label:  gn,
				Action: func() { a.triggerIndex(gn) },
			})
		}
	}

	indexItems = append(indexItems,
		fyne.NewMenuItemSeparator(),
		&fyne.MenuItem{Label: "Compact Database...", Action: a.triggerCompact},
	)

	indexMenu := &fyne.MenuItem{
		Label:     "Index",
		ChildMenu: fyne.NewMenu("", indexItems...),
	}

	// Disable index menu while indexing.
	if a.indexingService.IsRunning() {
		indexMenu.Disabled = true
	}

	menu.Items = append(menu.Items, indexMenu)
	menu.Items = append(menu.Items,
		&fyne.MenuItem{Label: "Settings...", Action: a.openSettings},
		&fyne.MenuItem{Label: "View Logs...", Action: a.openLogs},
		fyne.NewMenuItemSeparator(),
		&fyne.MenuItem{Label: "Quit", Action: func() { a.fyneApp.Quit() }},
	)

	if desk, ok := a.fyneApp.(desktop.App); ok {
		desk.SetSystemTrayMenu(menu)
	}
}

func (a *App) mcpMenuItem() *fyne.MenuItem {
	var label string
	switch {
	case a.mcpService.IsRunning():
		label = fmt.Sprintf("MCP: Running (:%d)", a.mcpService.Port())
	case a.mcpStarting:
		label = "MCP: Starting..."
	default:
		label = "MCP: Stopped"
	}
	return &fyne.MenuItem{
		Label:    label,
		Action:   func() { a.toggleMCP() },
		Disabled: a.mcpStarting,
	}
}

func (a *App) statusMenuItem() *fyne.MenuItem {
	a.statusMu.Lock()
	label := a.statusLabel
	a.statusMu.Unlock()

	if a.indexingService.IsRunning() {
		current := a.indexingService.CurrentLabel()
		if strings.HasPrefix(current, "compacting") {
			label = "Compacting database..."
		} else {
			label = fmt.Sprintf("Indexing: %s...", current)
		}
	}
	return &fyne.MenuItem{
		Label:    label,
		Disabled: true,
	}
}

func (a *App) toggleMCP() {
	if a.mcpService.IsRunning() {
		a.mcpService.Stop()
	} else {
		a.cfgMu.RLock()
		port := a.cfg.GUI.MCPPort
		a.cfgMu.RUnlock()

		if err := a.mcpService.Start(port); err != nil {
			slog.Error("failed to start MCP", "err", err)
			a.fyneApp.SendNotification(fyne.NewNotification("local-rag", "Failed to start MCP: "+err.Error()))
		}
	}
	a.requestRebuild()
}

func (a *App) triggerIndex(collection string) {
	if a.indexingService.IsRunning() {
		return
	}

	a.cfgMu.RLock()
	c := a.cfg
	a.cfgMu.RUnlock()

	onComplete := func(err error) {
		msg := "Indexing completed"
		if err != nil {
			msg = "Indexing error: " + err.Error()
		}
		fyne.Do(func() {
			a.fyneApp.SendNotification(fyne.NewNotification("local-rag", msg))
		})
		a.updateStatus()
	}

	if collection == "" {
		go a.indexingService.IndexAll(c, onComplete)
	} else {
		go a.indexingService.IndexCollection(collection, c, onComplete)
	}
	// Rebuild after a short delay to show "Indexing: ..." status.
	go func() {
		time.Sleep(200 * time.Millisecond)
		a.requestRebuild()
	}()
}

// triggerCompact starts a compaction from the menu. Progress and the size
// before and after go to the log (View Logs...); a notification reports the
// outcome.
func (a *App) triggerCompact() {
	if a.indexingService.IsRunning() {
		return
	}
	a.cfgMu.RLock()
	c := a.cfg
	a.cfgMu.RUnlock()

	a.startCompaction(c, "menu")
}

// startCompaction runs a compaction in the background and notifies when it
// ends.
func (a *App) startCompaction(c *config.Config, reason string) {
	go a.indexingService.Compact(c, func(res *db.CompactResult, err error) {
		var msg string
		switch {
		case err != nil:
			msg = "Compaction failed: " + err.Error()
		case !res.Vacuumed:
			msg = "Compaction: nothing to reclaim"
		default:
			msg = fmt.Sprintf("Database compacted (%s): %s -> %s", reason,
				db.FormatBytes(res.Before.FileBytes), db.FormatBytes(res.After.FileBytes))
		}
		fyne.Do(func() {
			a.fyneApp.SendNotification(fyne.NewNotification("local-rag", msg))
		})
		a.updateStatus()
	})
	go func() {
		time.Sleep(200 * time.Millisecond)
		a.requestRebuild()
	}()
}

func (a *App) updateStatus() {
	a.cfgMu.RLock()
	c := a.cfg
	a.cfgMu.RUnlock()

	ov := a.statusService.GetOverview(c)

	a.statusMu.Lock()
	a.statusLabel = fmt.Sprintf("%d collections, %d chunks", ov.CollectionCount, ov.ChunkCount)
	a.statusMu.Unlock()

	a.requestRebuild()
}

// ---------------------------------------------------------------------------
// Timers
// ---------------------------------------------------------------------------

func (a *App) statusTimer() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			a.updateStatus()
		case <-a.done:
			return
		}
	}
}

func (a *App) autoReindexTimer() {
	// Check every 60 seconds whether a reindex is due. This lets the timer
	// pick up config changes (enable/disable, interval) without a restart.
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			a.tryAutoReindex("timer")
		case <-a.done:
			return
		}
	}
}

// tryAutoReindex triggers a full reindex only if auto-reindex is enabled, the
// configured interval has elapsed since the last reindex, and no indexing is
// already running. Called by both the wake handler and the periodic timer.
func (a *App) tryAutoReindex(reason string) {
	a.cfgMu.RLock()
	autoReindex := a.cfg.GUI.AutoReindex
	minutes := a.cfg.GUI.AutoReindexIntervalMinutes
	c := a.cfg
	a.cfgMu.RUnlock()

	if !autoReindex || minutes <= 0 {
		return
	}
	if a.indexingService.IsRunning() {
		return
	}

	interval := time.Duration(minutes) * time.Minute

	a.lastReindexMu.Lock()
	if time.Since(a.lastReindex) < interval {
		a.lastReindexMu.Unlock()
		slog.Debug("skipping auto-reindex, interval not reached", "reason", reason)
		return
	}
	a.lastReindex = time.Now()
	a.lastReindexMu.Unlock()

	slog.Info("auto-reindex triggered", "reason", reason, "interval", interval)
	go func() {
		a.indexingService.IndexAll(c, func(err error) {
			if err == nil {
				fyne.Do(func() {
					a.fyneApp.SendNotification(fyne.NewNotification("local-rag", "Re-index completed ("+reason+")"))
				})
			}
			a.requestRebuild()
		})
		a.requestRebuild()
	}()
}

// compactStartupDelay is how long after startup the auto-compaction timer
// takes its first measurement.
const compactStartupDelay = 10 * time.Minute

func (a *App) autoCompactTimer() {
	// Like the reindex timer, tick every minute so config changes apply
	// without a restart; the configured interval decides when to measure.
	// The first check runs shortly after startup, not one interval later: the
	// app restarts with every login, so a laptop that is rebooted daily would
	// otherwise never reach a 24 h interval at all. The delay keeps it clear
	// of the startup reindex.
	select {
	case <-time.After(compactStartupDelay):
	case <-a.done:
		return
	}
	a.tryAutoCompact()

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			a.tryAutoCompact()
		case <-a.done:
			return
		}
	}
}

// tryAutoCompact measures the dead vector space once per configured interval
// and compacts only when it crosses both thresholds. Measuring is cheap (row
// and chunk counts); compacting rewrites the whole file, so it must earn it.
func (a *App) tryAutoCompact() {
	a.cfgMu.RLock()
	c := a.cfg
	gc := a.cfg.GUI
	a.cfgMu.RUnlock()

	if !gc.AutoCompact || gc.AutoCompactCheckIntervalMinutes <= 0 {
		return
	}
	if a.indexingService.IsRunning() {
		return
	}
	interval := time.Duration(gc.AutoCompactCheckIntervalMinutes) * time.Minute
	a.lastReindexMu.Lock()
	if time.Since(a.lastCompactCheck) < interval {
		a.lastReindexMu.Unlock()
		return
	}
	a.lastCompactCheck = time.Now()
	a.lastReindexMu.Unlock()

	decision, err := checkAutoCompact(c)
	if err != nil {
		slog.Warn("auto-compact check failed", "err", err)
		return
	}
	if decision != "" {
		if strings.HasPrefix(decision, db.ErrInsufficientSpace.Error()) {
			slog.Warn("auto-compact: due, but skipped", "reason", decision)
		} else {
			slog.Info("auto-compact: skipped", "reason", decision)
		}
		return
	}
	slog.Info("auto-compact triggered")
	a.startCompaction(c, "automatic")
}

// checkAutoCompact returns "" when the database should be compacted now, or
// the reason it should not.
func checkAutoCompact(c *config.Config) (string, error) {
	dbPath := c.ExpandedDBPath()
	conn, err := db.Open(dbPath)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	st, err := db.GetCompactionStats(conn, dbPath)
	if err != nil {
		return "", err
	}
	return compactDecision(st, c.GUI, db.CheckSpace(db.RequiredSpace(st, dbPath), nil)), nil
}

// compactDecision applies the auto-compact thresholds to measured stats.
// spaceErr is the result of the free-space check.
func compactDecision(st db.CompactionStats, gc config.GUIConfig, spaceErr error) string {
	deadPct := st.DeadShare() * 100
	reclaimMB := st.EstReclaimBytes / (1024 * 1024)
	switch {
	case deadPct < float64(gc.AutoCompactMinDeadPercent):
		return fmt.Sprintf("dead share %.0f%% below threshold %d%%", deadPct, gc.AutoCompactMinDeadPercent)
	case reclaimMB < int64(gc.AutoCompactMinReclaimMB):
		return fmt.Sprintf("would reclaim %d MB, below threshold %d MB", reclaimMB, gc.AutoCompactMinReclaimMB)
	case spaceErr != nil:
		return spaceErr.Error()
	}
	return ""
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func nameToCollectionKey(display string) string {
	switch display {
	case "Obsidian":
		return "obsidian"
	case "Email":
		return "email"
	case "Calibre":
		return "calibre"
	case "RSS":
		return "rss"
	default:
		return display
	}
}

// ReloadConfig re-reads config.json and updates the app's config reference.
func (a *App) ReloadConfig() {
	cfg, err := config.Load("")
	if err != nil {
		slog.Error("reload config failed", "err", err)
		return
	}
	a.cfgMu.Lock()
	a.cfg = cfg
	a.cfgMu.Unlock()
	a.requestRebuild()
}
