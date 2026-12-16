package gui

import (
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"github.com/sebastianhutter/local-rag-go/internal/config"
)

// minHeightLayout forces a minimum height on its single child.
type minHeightLayout struct {
	minH float32
}

func (l *minHeightLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	w := float32(0)
	for _, o := range objects {
		if s := o.MinSize(); s.Width > w {
			w = s.Width
		}
	}
	return fyne.NewSize(w, l.minH)
}

func (l *minHeightLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	for _, o := range objects {
		o.Resize(size)
		o.Move(fyne.NewPos(0, 0))
	}
}

// withMinHeight wraps a canvas object so it has at least the given height.
func withMinHeight(obj fyne.CanvasObject, h float32) *fyne.Container {
	return container.New(&minHeightLayout{minH: h}, obj)
}

var _ fyne.Layout = (*minHeightLayout)(nil)

func (a *App) openSettings() {
	// Raise existing window if already open.
	if a.settingsWin != nil {
		a.settingsWin.Show()
		a.settingsWin.RequestFocus()
		return
	}

	w := a.fyneApp.NewWindow("local-rag Settings")
	w.Resize(fyne.NewSize(700, 500))
	a.settingsWin = w

	// Work on a copy of the config so cancel discards changes.
	cfg := *a.cfg

	// Build all 9 tabs.
	generalTab := a.buildGeneralTab(&cfg, w)
	sourcesTab := a.buildSourcesTab(&cfg, w)
	repositoriesTab := a.buildRepositoriesTab(&cfg, w)
	projectsTab := a.buildProjectsTab(&cfg, w)
	searchTab := a.buildSearchTab(&cfg)
	graphTab := a.buildGraphTab(&cfg)
	ocrTab := a.buildOCRTab(&cfg)
	mcpTab := a.buildMCPTab(&cfg, w)
	collectionsTab := a.buildCollectionsTab(&cfg, w)

	tabs := container.NewAppTabs(
		container.NewTabItem("General", generalTab),
		container.NewTabItem("Sources", sourcesTab),
		container.NewTabItem("Repositories", repositoriesTab),
		container.NewTabItem("Projects", projectsTab),
		container.NewTabItem("Search", searchTab),
		container.NewTabItem("Graph", graphTab),
		container.NewTabItem("OCR", ocrTab),
		container.NewTabItem("MCP & Scheduling", mcpTab),
		container.NewTabItem("Collections", collectionsTab),
	)

	saveBtn := widget.NewButton("Save", func() {
		if err := config.Save(&cfg, ""); err != nil {
			slog.Error("save config failed", "err", err)
			dialog.ShowError(err, w)
			return
		}
		// Sync launchd plist with start-on-login setting.
		if err := SetStartOnLogin(cfg.GUI.StartOnLogin); err != nil {
			slog.Error("set start-on-login failed", "err", err)
		}
		a.ReloadConfig()
		dialog.ShowInformation("Settings Saved",
			"Some changes require a restart to take effect.\nPlease quit and relaunch local-rag.",
			w)
	})

	cancelBtn := widget.NewButton("Cancel", func() {
		w.Close()
	})

	buttons := container.NewHBox(saveBtn, cancelBtn)
	content := container.NewBorder(nil, buttons, nil, nil, tabs)

	w.SetContent(content)
	w.SetOnClosed(func() {
		a.settingsWin = nil
	})
	w.Show()
}

// ---------------------------------------------------------------------------
// Tab 1 — General
// ---------------------------------------------------------------------------

func (a *App) buildGeneralTab(cfg *config.Config, w fyne.Window) fyne.CanvasObject {
	dbPathEntry := widget.NewEntry()
	dbPathEntry.SetText(cfg.DBPath)
	dbPathEntry.OnChanged = func(s string) { cfg.DBPath = s }

	dbBrowseBtn := widget.NewButton("Browse", func() {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if uri != nil {
				dbPathEntry.SetText(uri.Path())
			}
		}, w)
	})

	modelSelect := widget.NewSelect(
		[]string{"bge-m3", "mxbai-embed-large", "nomic-embed-text"},
		func(s string) { cfg.EmbeddingModel = s },
	)
	modelSelect.SetSelected(cfg.EmbeddingModel)

	dimEntry := widget.NewEntry()
	dimEntry.SetText(strconv.Itoa(cfg.EmbeddingDimensions))
	dimEntry.Validator = intValidator(1, 8192)
	dimEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.EmbeddingDimensions = v
		}
	}

	batchEntry := widget.NewEntry()
	batchEntry.SetText(strconv.Itoa(cfg.EmbeddingBatchSize))
	batchEntry.Validator = intValidator(1, 512)
	batchEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.EmbeddingBatchSize = v
		}
	}

	workersEntry := widget.NewEntry()
	workersEntry.SetText(strconv.Itoa(cfg.EmbeddingWorkers))
	workersEntry.Validator = intValidator(1, 32)
	workersEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.EmbeddingWorkers = v
		}
	}

	// llama.cpp must fit an entire embedding input into one physical batch, so
	// a chunk longer than this is rejected outright. Matching the model's
	// context length means anything Ollama accepts can also be processed.
	numBatchEntry := widget.NewEntry()
	numBatchEntry.SetText(strconv.Itoa(cfg.EmbeddingNumBatch))
	numBatchEntry.Validator = intValidator(0, 65536)
	numBatchEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.EmbeddingNumBatch = v
		}
	}

	chunkEntry := widget.NewEntry()
	chunkEntry.SetText(strconv.Itoa(cfg.ChunkSizeTokens))
	chunkEntry.Validator = intValidator(50, 10000)
	chunkEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.ChunkSizeTokens = v
		}
	}

	overlapEntry := widget.NewEntry()
	overlapEntry.SetText(strconv.Itoa(cfg.ChunkOverlapTokens))
	overlapEntry.Validator = intValidator(0, 1000)
	overlapEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.ChunkOverlapTokens = v
		}
	}

	// Cloud-storage folders (OneDrive, iCloud Drive, Google Drive, Synology
	// Drive) can contain files that exist only online. Reading one makes macOS
	// download it first, so indexing such a folder can take hours and pull down
	// gigabytes. Skipping is the default.
	placeholderCheck := widget.NewCheck("Skip files that are not downloaded locally", func(b bool) {
		cfg.SkipCloudPlaceholders = b
	})
	placeholderCheck.SetChecked(cfg.SkipCloudPlaceholders)

	form := widget.NewForm(
		widget.NewFormItem("Database path", container.NewBorder(nil, nil, nil, dbBrowseBtn, dbPathEntry)),
		widget.NewFormItem("Embedding model", modelSelect),
		widget.NewFormItem("Embedding dimensions", dimEntry),
		widget.NewFormItem("Embedding batch size", batchEntry),
		widget.NewFormItem("Embedding workers", workersEntry),
		widget.NewFormItem("Ollama num_batch (0 = server default)", numBatchEntry),
		widget.NewFormItem("Chunk size (tokens)", chunkEntry),
		widget.NewFormItem("Chunk overlap (tokens)", overlapEntry),
	)

	// Ordered list of Ollama endpoints. The first one that is reachable and
	// already serves the embedding model is used; empty falls back to local.
	hostsList := newStringListWidget(&cfg.EmbeddingHosts, "Add Ollama Host", w, false)

	return container.NewVScroll(container.NewVBox(
		widget.NewCard("General", "", form),
		widget.NewCard(
			"Cloud Storage",
			"OneDrive, iCloud Drive, Google Drive and Synology Drive can keep files online-only. "+
				"Indexing one downloads it first, which is slow and uses disk. "+
				"Uncheck to download and index them anyway.",
			placeholderCheck,
		),
		widget.NewCard(
			"Ollama Hosts",
			"Ordered; first reachable host that has the model is used. Empty = local. e.g. http://192.168.30.90:11434",
			hostsList,
		),
	))
}

// ---------------------------------------------------------------------------
// Tab 2 — Sources
// ---------------------------------------------------------------------------

func (a *App) buildSourcesTab(cfg *config.Config, w fyne.Window) fyne.CanvasObject {
	// Obsidian vaults
	vaultsList := newStringListWidget(&cfg.ObsidianVaults, "Add Vault", w, true)

	// Exclude folders
	excludeList := newStringListWidget(&cfg.ObsidianExcludeFolders, "Add Folder", w, false)

	// eM Client path
	emEntry := widget.NewEntry()
	emEntry.SetText(cfg.EmclientDBPath)
	emEntry.OnChanged = func(s string) { cfg.EmclientDBPath = s }
	emBrowse := widget.NewButton("Browse", func() {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if uri != nil {
				emEntry.SetText(uri.Path())
			}
		}, w)
	})

	// Calibre libraries
	calibreList := newStringListWidget(&cfg.CalibreLibraries, "Add Library", w, true)

	// NetNewsWire path
	nnwEntry := widget.NewEntry()
	nnwEntry.SetText(cfg.NetnewswireDBPath)
	nnwEntry.OnChanged = func(s string) { cfg.NetnewswireDBPath = s }
	nnwBrowse := widget.NewButton("Browse", func() {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if uri != nil {
				nnwEntry.SetText(uri.Path())
			}
		}, w)
	})

	return container.NewVScroll(container.NewVBox(
		widget.NewCard("Obsidian Vaults", "", vaultsList),
		widget.NewCard("Exclude Folders", "", excludeList),
		widget.NewCard("eM Client", "", container.NewBorder(nil, nil, nil, emBrowse, emEntry)),
		widget.NewCard("Calibre Libraries", "", calibreList),
		widget.NewCard("NetNewsWire", "", container.NewBorder(nil, nil, nil, nnwBrowse, nnwEntry)),
	))
}

// ---------------------------------------------------------------------------
// Tab 3 — Repositories
// ---------------------------------------------------------------------------

func (a *App) buildRepositoriesTab(cfg *config.Config, w fyne.Window) fyne.CanvasObject {
	if cfg.Repositories == nil {
		cfg.Repositories = make(map[string][]string)
	}

	reposBox := container.NewVBox()

	var rebuild func()
	rebuild = func() {
		reposBox.RemoveAll()
		if len(cfg.Repositories) == 0 {
			reposBox.Add(widget.NewLabel("No repositories configured."))
			return
		}
		for repoName, repos := range cfg.Repositories {
			rn := repoName
			header := widget.NewLabel(rn)
			header.TextStyle.Bold = true

			removeBtn := widget.NewButton("Remove", func() {
				dialog.ShowConfirm("Remove Repository Collection",
					fmt.Sprintf("Remove '%s' and all its repos?", rn),
					func(yes bool) {
						if yes {
							delete(cfg.Repositories, rn)
							rebuild()
						}
					}, w)
			})

			reposBox.Add(container.NewHBox(header, removeBtn))
			for _, repo := range repos {
				repoLabel := widget.NewLabel("    " + repo)
				repoLabel.Wrapping = fyne.TextTruncate
				reposBox.Add(repoLabel)
			}
			reposBox.Add(widget.NewSeparator())
		}
	}
	rebuild()

	addCollectionBtn := widget.NewButton("Add Collection", func() {
		entry := widget.NewEntry()
		entry.SetPlaceHolder("Collection name")
		dialog.ShowForm("Add Repository Collection", "Add", "Cancel",
			[]*widget.FormItem{widget.NewFormItem("Name", entry)},
			func(ok bool) {
				if ok && entry.Text != "" {
					cfg.Repositories[entry.Text] = []string{}
					rebuild()
				}
			}, w)
	})

	addRepoBtn := widget.NewButton("Add Path", func() {
		if len(cfg.Repositories) == 0 {
			dialog.ShowInformation("No Collections", "Create a repository collection first.", w)
			return
		}
		var names []string
		for name := range cfg.Repositories {
			names = append(names, name)
		}
		sel := widget.NewSelect(names, nil)
		sel.SetSelected(names[0])
		dialog.ShowForm("Select Collection", "Next", "Cancel",
			[]*widget.FormItem{widget.NewFormItem("Collection", sel)},
			func(ok bool) {
				if !ok || sel.Selected == "" {
					return
				}
				collection := sel.Selected
				dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
					if uri != nil {
						cfg.Repositories[collection] = append(cfg.Repositories[collection], uri.Path())
						rebuild()
					}
				}, w)
			}, w)
	})

	// Git history months
	historyEntry := widget.NewEntry()
	historyEntry.SetText(strconv.Itoa(cfg.GitHistoryInMonths))
	historyEntry.Validator = intValidator(0, 120)
	historyEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.GitHistoryInMonths = v
		}
	}

	// Commit blacklist
	blacklistWidget := newStringListWidget(&cfg.GitCommitSubjectBlacklist, "Add Pattern", w, false)

	buttons := container.NewHBox(addCollectionBtn, addRepoBtn)

	return container.NewVScroll(container.NewVBox(
		widget.NewCard("Repositories", "", container.NewVBox(buttons, reposBox)),
		widget.NewCard("Git History", "",
			widget.NewForm(
				widget.NewFormItem("History months", historyEntry),
			)),
		widget.NewCard("Commit Subject Blacklist", "", blacklistWidget),
	))
}

// ---------------------------------------------------------------------------
// Tab 4 — Projects
// ---------------------------------------------------------------------------

func (a *App) buildProjectsTab(cfg *config.Config, w fyne.Window) fyne.CanvasObject {
	if cfg.Projects == nil {
		cfg.Projects = make(map[string][]string)
	}

	projectsBox := container.NewVBox()

	var rebuild func()
	rebuild = func() {
		projectsBox.RemoveAll()
		if len(cfg.Projects) == 0 {
			projectsBox.Add(widget.NewLabel("No projects configured."))
			return
		}
		for projectName, paths := range cfg.Projects {
			pn := projectName
			header := widget.NewLabel(pn)
			header.TextStyle.Bold = true

			removeBtn := widget.NewButton("Remove Project", func() {
				dialog.ShowConfirm("Remove Project",
					fmt.Sprintf("Remove project '%s' and all its paths?", pn),
					func(yes bool) {
						if yes {
							delete(cfg.Projects, pn)
							rebuild()
						}
					}, w)
			})

			projectsBox.Add(container.NewHBox(header, removeBtn))
			for _, p := range paths {
				pathLabel := widget.NewLabel("    " + p)
				pathLabel.Wrapping = fyne.TextTruncate
				projectsBox.Add(pathLabel)
			}
			projectsBox.Add(widget.NewSeparator())
		}
	}
	rebuild()

	addProjectBtn := widget.NewButton("Add Project", func() {
		entry := widget.NewEntry()
		entry.SetPlaceHolder("Project name")
		dialog.ShowForm("Add Project", "Add", "Cancel",
			[]*widget.FormItem{widget.NewFormItem("Name", entry)},
			func(ok bool) {
				if ok && entry.Text != "" {
					cfg.Projects[entry.Text] = []string{}
					rebuild()
				}
			}, w)
	})

	addPathBtn := widget.NewButton("Add Path", func() {
		if len(cfg.Projects) == 0 {
			dialog.ShowInformation("No Projects", "Create a project first.", w)
			return
		}
		var names []string
		for name := range cfg.Projects {
			names = append(names, name)
		}
		sel := widget.NewSelect(names, nil)
		sel.SetSelected(names[0])
		dialog.ShowForm("Select Project", "Next", "Cancel",
			[]*widget.FormItem{widget.NewFormItem("Project", sel)},
			func(ok bool) {
				if !ok || sel.Selected == "" {
					return
				}
				project := sel.Selected
				dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
					if uri != nil {
						cfg.Projects[project] = append(cfg.Projects[project], uri.Path())
						rebuild()
					}
				}, w)
			}, w)
	})

	buttons := container.NewHBox(addProjectBtn, addPathBtn)

	return container.NewVScroll(container.NewVBox(
		widget.NewCard("Projects", "", container.NewVBox(buttons, projectsBox)),
	))
}

// ---------------------------------------------------------------------------
// Tab 5 — Search
// ---------------------------------------------------------------------------

func (a *App) buildSearchTab(cfg *config.Config) fyne.CanvasObject {
	topKEntry := widget.NewEntry()
	topKEntry.SetText(strconv.Itoa(cfg.SearchDefaults.TopK))
	topKEntry.Validator = intValidator(1, 1000)
	topKEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.SearchDefaults.TopK = v
		}
	}

	rrfKEntry := widget.NewEntry()
	rrfKEntry.SetText(strconv.Itoa(cfg.SearchDefaults.RRFK))
	rrfKEntry.Validator = intValidator(1, 1000)
	rrfKEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.SearchDefaults.RRFK = v
		}
	}

	vecEntry := widget.NewEntry()
	vecEntry.SetText(fmt.Sprintf("%.2f", cfg.SearchDefaults.VectorWeight))
	vecEntry.OnChanged = func(s string) {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			cfg.SearchDefaults.VectorWeight = v
		}
	}

	ftsEntry := widget.NewEntry()
	ftsEntry.SetText(fmt.Sprintf("%.2f", cfg.SearchDefaults.FTSWeight))
	ftsEntry.OnChanged = func(s string) {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			cfg.SearchDefaults.FTSWeight = v
		}
	}

	excludeEntry := widget.NewEntry()
	excludeEntry.SetText(strings.Join(cfg.SearchDefaults.ExcludeCollections, ", "))
	excludeEntry.SetPlaceHolder("claude-sessions, logs")
	excludeEntry.OnChanged = func(s string) {
		var names []string
		for _, name := range strings.Split(s, ",") {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
			}
		}
		cfg.SearchDefaults.ExcludeCollections = names
	}

	form := widget.NewForm(
		widget.NewFormItem("Top K results", topKEntry),
		widget.NewFormItem("RRF K parameter", rrfKEntry),
		widget.NewFormItem("Vector weight", vecEntry),
		widget.NewFormItem("FTS weight", ftsEntry),
		widget.NewFormItem("Exclude from default search", excludeEntry),
	)

	return container.NewVScroll(container.NewVBox(
		form,
		widget.NewLabel("Collections listed above are skipped when a search does not name a\n"+
			"collection. Searching one by name still works — this only keeps a large\n"+
			"collection from crowding the default sweep. Comma-separated."),
	))
}

// ---------------------------------------------------------------------------
// Tab 6 — Graph
// ---------------------------------------------------------------------------

func (a *App) buildGraphTab(cfg *config.Config) fyne.CanvasObject {
	sendersEntry := widget.NewMultiLineEntry()
	sendersEntry.SetText(strings.Join(cfg.Graph.MentionExcludeSenders, "\n"))
	sendersEntry.SetPlaceHolder("jira@\nnoreply@")
	sendersEntry.OnChanged = func(s string) {
		var senders []string
		for _, line := range strings.Split(s, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				senders = append(senders, line)
			}
		}
		cfg.Graph.MentionExcludeSenders = senders
	}

	registryEntry := widget.NewMultiLineEntry()
	registryEntry.SetText(formatRegistryPaths(cfg.Graph.TerraformRegistryPaths))
	registryEntry.SetPlaceHolder("registry.example.com/modules = terraform/v2, terraform/modules")
	registryEntry.OnChanged = func(s string) {
		cfg.Graph.TerraformRegistryPaths = parseRegistryPaths(s)
	}

	return container.NewVScroll(container.NewVBox(
		widget.NewCard("Ticket mentions", "One sender per line, matched anywhere in the sender field",
			container.NewVBox(
				widget.NewLabel("Mail from these senders is ignored when linking documents to the\n"+
					"tickets they name. Tracker notifications name a ticket without\n"+
					"referring to it, so the link adds nothing the ticket already holds --\n"+
					"and because nothing mentions a notification in turn, it looks highly\n"+
					"specific and crowds out the real references."),
				sendersEntry,
			)),
		widget.NewCard("Terraform module registries", "One per line: registry prefix = path, path, ...",
			container.NewVBox(
				widget.NewLabel("Where a private registry's modules live in your checkouts, so that\n"+
					"source = \"registry/<name>/aws\" can be linked to the module it means.\n"+
					"A module name alone is too generic to resolve -- \"s3\" matches a folder\n"+
					"in almost every repo -- so the path has to be stated.\n\n"+
					"List several paths where one registry spans repositories, or where a\n"+
					"module exists under two layouts at once: the first match wins, so put\n"+
					"the layout callers actually mean first. Relative and git:: sources need\n"+
					"no entry; public registries are left alone."),
				registryEntry,
			)),
		widget.NewLabel("Changes take effect on the next 'local-rag graph rebuild'."),
	))
}

// formatRegistryPaths renders the map as one "prefix = path, path" per line.
func formatRegistryPaths(m map[string][]string) string {
	prefixes := make([]string, 0, len(m))
	for prefix := range m {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	var lines []string
	for _, prefix := range prefixes {
		lines = append(lines, prefix+" = "+strings.Join(m[prefix], ", "))
	}
	return strings.Join(lines, "\n")
}

// parseRegistryPaths reads that format back. A line without an "=" is
// incomplete rather than wrong -- someone is still typing it -- so it is
// ignored instead of discarding what is already there.
func parseRegistryPaths(text string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(text, "\n") {
		prefix, rest, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			continue
		}
		var paths []string
		for _, p := range strings.Split(rest, ",") {
			if p = strings.TrimSpace(p); p != "" {
				paths = append(paths, p)
			}
		}
		if len(paths) > 0 {
			out[prefix] = paths
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Tab 7 — OCR
// ---------------------------------------------------------------------------

func (a *App) buildOCRTab(cfg *config.Config) fyne.CanvasObject {
	enabledCheck := widget.NewCheck("Enable OCR fallback for scanned PDFs", func(b bool) {
		cfg.OCR.Enabled = b
	})
	enabledCheck.Checked = cfg.OCR.Enabled

	langEntry := widget.NewEntry()
	langEntry.SetText(strings.Join(cfg.OCR.Languages, ", "))
	langEntry.SetPlaceHolder("eng, deu")
	langEntry.OnChanged = func(s string) {
		var langs []string
		for _, l := range strings.Split(s, ",") {
			l = strings.TrimSpace(l)
			if l != "" {
				langs = append(langs, l)
			}
		}
		if len(langs) == 0 {
			langs = []string{"eng"}
		}
		cfg.OCR.Languages = langs
	}

	maxPagesEntry := widget.NewEntry()
	maxPagesEntry.SetText(strconv.Itoa(cfg.OCR.MaxPages))
	maxPagesEntry.Validator = intValidator(1, 10000)
	maxPagesEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.OCR.MaxPages = v
		}
	}

	maxSizeEntry := widget.NewEntry()
	maxSizeEntry.SetText(strconv.Itoa(cfg.OCR.MaxFileSizeMB))
	maxSizeEntry.Validator = intValidator(1, 10000)
	maxSizeEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.OCR.MaxFileSizeMB = v
		}
	}

	minWordsEntry := widget.NewEntry()
	minWordsEntry.SetText(strconv.Itoa(cfg.OCR.MinWordCount))
	minWordsEntry.Validator = intValidator(0, 1000)
	minWordsEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.OCR.MinWordCount = v
		}
	}

	form := widget.NewForm(
		widget.NewFormItem("Languages", langEntry),
		widget.NewFormItem("Max pages", maxPagesEntry),
		widget.NewFormItem("Max file size (MB)", maxSizeEntry),
		widget.NewFormItem("Min word count", minWordsEntry),
	)

	helpLabel := widget.NewLabel("Requires: brew install tesseract\nPages with fewer words than the threshold are rendered and OCR'd via tesseract.")
	helpLabel.Wrapping = fyne.TextWrapWord

	return container.NewVScroll(container.NewVBox(
		enabledCheck,
		form,
		widget.NewSeparator(),
		helpLabel,
	))
}

// ---------------------------------------------------------------------------
// Tab 6 — MCP & Scheduling
// ---------------------------------------------------------------------------

func (a *App) buildMCPTab(cfg *config.Config, w fyne.Window) fyne.CanvasObject {
	autoStartCheck := widget.NewCheck("Auto-start MCP server", func(b bool) {
		cfg.GUI.AutoStartMCP = b
	})
	autoStartCheck.Checked = cfg.GUI.AutoStartMCP

	portEntry := widget.NewEntry()
	portEntry.SetText(strconv.Itoa(cfg.GUI.MCPPort))
	portEntry.Validator = intValidator(1024, 65535)
	portEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.GUI.MCPPort = v
		}
	}

	// Registration help text.
	regHelp := widget.NewMultiLineEntry()
	regHelp.Disable()
	regHelp.SetText(fmt.Sprintf(`Claude Code (.mcp.json):
{
  "mcpServers": {
    "local-rag": {
      "type": "http",
      "url": "http://127.0.0.1:%d/mcp"
    }
  }
}

Claude Desktop (claude_desktop_config.json):
{
  "mcpServers": {
    "local-rag": {
      "command": "/Applications/local-rag.app/Contents/MacOS/local-rag",
      "args": ["serve"]
    }
  }
}`, cfg.GUI.MCPPort))

	autoReindexCheck := widget.NewCheck("Auto-reindex periodically", func(b bool) {
		cfg.GUI.AutoReindex = b
	})
	autoReindexCheck.Checked = cfg.GUI.AutoReindex

	intervalEntry := widget.NewEntry()
	intervalEntry.SetText(strconv.Itoa(cfg.GUI.AutoReindexIntervalMinutes))
	intervalEntry.Validator = intValidator(1, 10080) // up to 7 days in minutes
	intervalEntry.OnChanged = func(s string) {
		if v, err := strconv.Atoi(s); err == nil {
			cfg.GUI.AutoReindexIntervalMinutes = v
		}
	}

	autoCompactCheck := widget.NewCheck("Compact the database when it has enough dead space", func(b bool) {
		cfg.GUI.AutoCompact = b
	})
	autoCompactCheck.Checked = cfg.GUI.AutoCompact

	intField := func(value int, lo, hi int, set func(int)) *widget.Entry {
		e := widget.NewEntry()
		e.SetText(strconv.Itoa(value))
		e.Validator = intValidator(lo, hi)
		e.OnChanged = func(s string) {
			if v, err := strconv.Atoi(s); err == nil {
				set(v)
			}
		}
		return e
	}
	compactIntervalEntry := intField(cfg.GUI.AutoCompactCheckIntervalMinutes, 60, 43200, func(v int) {
		cfg.GUI.AutoCompactCheckIntervalMinutes = v
	})
	compactDeadEntry := intField(cfg.GUI.AutoCompactMinDeadPercent, 1, 99, func(v int) {
		cfg.GUI.AutoCompactMinDeadPercent = v
	})
	compactReclaimEntry := intField(cfg.GUI.AutoCompactMinReclaimMB, 0, 1048576, func(v int) {
		cfg.GUI.AutoCompactMinReclaimMB = v
	})

	startOnLoginCheck := widget.NewCheck("Start on login", func(b bool) {
		cfg.GUI.StartOnLogin = b
	})
	startOnLoginCheck.Checked = cfg.GUI.StartOnLogin

	return container.NewVScroll(container.NewVBox(
		widget.NewCard("MCP Server", "", container.NewVBox(
			autoStartCheck,
			widget.NewForm(widget.NewFormItem("Port", portEntry)),
		)),
		widget.NewCard("Registration", "", regHelp),
		widget.NewCard("Scheduling", "", container.NewVBox(
			autoReindexCheck,
			widget.NewForm(widget.NewFormItem("Interval (minutes)", intervalEntry)),
			startOnLoginCheck,
		)),
		widget.NewCard("Compaction", "Deleted vectors leave dead space that only a compaction reclaims. "+
			"It rewrites the whole file, so it runs only when both thresholds are met.", container.NewVBox(
			autoCompactCheck,
			widget.NewForm(
				widget.NewFormItem("Check every (minutes)", compactIntervalEntry),
				widget.NewFormItem("Min. dead share (%)", compactDeadEntry),
				widget.NewFormItem("Min. reclaimable (MB)", compactReclaimEntry),
			),
		)),
	))
}

// ---------------------------------------------------------------------------
// Tab 6 — Collections
// ---------------------------------------------------------------------------

func (a *App) buildCollectionsTab(cfg *config.Config, w fyne.Window) fyne.CanvasObject {
	// Summary label — start with placeholder, load in background.
	summaryLabel := widget.NewLabel("Loading...")

	// Collection data — start empty, load in background.
	var collections []CollectionInfo

	headers := []string{"Enabled", "Name", "Type", "Chunks", "Last Indexed"}

	table := widget.NewTable(
		// length
		func() (int, int) {
			return len(collections) + 1, len(headers) // +1 for header row
		},
		// create
		func() fyne.CanvasObject {
			return widget.NewLabel("template text here")
		},
		// update
		func(id widget.TableCellID, o fyne.CanvasObject) {
			label := o.(*widget.Label)
			if id.Row == 0 {
				label.SetText(headers[id.Col])
				label.TextStyle.Bold = true
				return
			}
			ci := collections[id.Row-1]
			switch id.Col {
			case 0:
				if ci.Enabled {
					label.SetText("Yes")
				} else {
					label.SetText("No")
				}
			case 1:
				label.SetText(ci.Name)
			case 2:
				label.SetText(ci.Type)
			case 3:
				label.SetText(strconv.Itoa(ci.ChunkCount))
			case 4:
				if ci.LastIndexed != "" {
					label.SetText(ci.LastIndexed)
				} else {
					label.SetText("never")
				}
			}
		},
	)

	// Set column widths.
	table.SetColumnWidth(0, 70)
	table.SetColumnWidth(1, 150)
	table.SetColumnWidth(2, 80)
	table.SetColumnWidth(3, 80)
	table.SetColumnWidth(4, 200)

	refreshData := func() {
		go func() {
			cols := a.statusService.GetCollections(cfg)
			if cols == nil {
				cols = []CollectionInfo{}
			}
			ov := a.statusService.GetOverview(cfg)
			ollamaStatus := "Offline"
			if a.statusService.CheckOllama() {
				ollamaStatus = "OK"
			}
			fyne.Do(func() {
				collections = cols
				summaryLabel.SetText(fmt.Sprintf(
					"DB: %.1f MB | %d collections | %d chunks | Ollama: %s",
					ov.DBSizeMB, ov.CollectionCount, ov.ChunkCount, ollamaStatus,
				))
				table.Refresh()
			})
		}()
	}

	refreshBtn := widget.NewButton("Refresh", func() {
		refreshData()
	})

	deleteBtn := widget.NewButton("Delete Collection...", func() {
		if len(collections) == 0 {
			return
		}
		var names []string
		for _, c := range collections {
			names = append(names, c.Name)
		}
		sel := widget.NewSelect(names, nil)
		sel.SetSelected(names[0])
		dialog.ShowForm("Delete Collection", "Delete", "Cancel",
			[]*widget.FormItem{widget.NewFormItem("Collection", sel)},
			func(ok bool) {
				if !ok || sel.Selected == "" {
					return
				}
				dialog.ShowConfirm("Confirm Delete",
					fmt.Sprintf("Delete collection '%s' and all its data?", sel.Selected),
					func(yes bool) {
						if !yes {
							return
						}
						a.deleteCollection(sel.Selected)
						// Refresh.
						collections = a.statusService.GetCollections(cfg)
						if collections == nil {
							collections = []CollectionInfo{}
						}
						table.Refresh()
					}, w)
			}, w)
	})

	buttons := container.NewHBox(refreshBtn, deleteBtn)

	// Load data asynchronously so the settings window opens instantly.
	refreshData()

	return container.NewBorder(
		container.NewVBox(summaryLabel, buttons), nil, nil, nil,
		table,
	)
}

func (a *App) deleteCollection(name string) {
	conn, err := openDB(a.cfg)
	if err != nil {
		slog.Error("delete collection: open DB failed", "err", err)
		return
	}
	defer conn.Close()

	var id int64
	err = conn.QueryRow("SELECT id FROM collections WHERE name = ?", name).Scan(&id)
	if err != nil {
		slog.Error("delete collection: not found", "name", name)
		return
	}

	conn.Exec("DELETE FROM vec_documents_bin WHERE document_id IN (SELECT id FROM documents WHERE collection_id = ?)", id)
	conn.Exec("DELETE FROM vec_documents WHERE document_id IN (SELECT id FROM documents WHERE collection_id = ?)", id)
	conn.Exec("DELETE FROM collections WHERE id = ?", id)
	slog.Info("deleted collection", "name", name)
}

// ---------------------------------------------------------------------------
// Shared widget helpers
// ---------------------------------------------------------------------------

// newStringListWidget creates a list widget for editing a string slice.
func newStringListWidget(items *[]string, addLabel string, w fyne.Window, folderPicker bool) fyne.CanvasObject {
	list := widget.NewList(
		func() int { return len(*items) },
		func() fyne.CanvasObject { return widget.NewLabel("template") },
		func(id widget.ListItemID, o fyne.CanvasObject) {
			o.(*widget.Label).SetText((*items)[id])
		},
	)
	list.OnSelected = func(id widget.ListItemID) {
		list.UnselectAll()
	}

	var addBtn *widget.Button
	if folderPicker {
		addBtn = widget.NewButton(addLabel, func() {
			dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
				if uri != nil {
					*items = append(*items, uri.Path())
					list.Refresh()
				}
			}, w)
		})
	} else {
		addBtn = widget.NewButton(addLabel, func() {
			entry := widget.NewEntry()
			dialog.ShowForm(addLabel, "Add", "Cancel",
				[]*widget.FormItem{widget.NewFormItem("Value", entry)},
				func(ok bool) {
					if ok && entry.Text != "" {
						*items = append(*items, entry.Text)
						list.Refresh()
					}
				}, w)
		})
	}

	removeBtn := widget.NewButton("Remove Last", func() {
		if len(*items) > 0 {
			*items = (*items)[:len(*items)-1]
			list.Refresh()
		}
	})

	buttons := container.NewHBox(addBtn, removeBtn)
	return container.NewBorder(nil, buttons, nil, nil, withMinHeight(list, 120))
}

// intValidator returns a fyne validator for integer values in [min, max].
func intValidator(min, max int) fyne.StringValidator {
	return func(s string) error {
		if s == "" {
			return nil
		}
		v, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("must be a number")
		}
		if v < min || v > max {
			return fmt.Errorf("must be between %d and %d", min, max)
		}
		return nil
	}
}
