package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sebastianhutter/local-rag-go/internal/config"
	"github.com/sebastianhutter/local-rag-go/internal/db"
)

var compactDryRun bool
var compactYes bool

var compactCmd = &cobra.Command{
	Use:   "compact",
	Short: "Reclaim the space of deleted vectors (no re-embedding)",
	Long: `Compact reclaims disk space left behind by deleted and re-indexed vectors.

sqlite-vec never frees the slot of a deleted vector, so every re-index of a
changed file leaks space. Compact copies the live vectors into freshly built
tables -- keeping every rowid and document id -- verifies the copy, swaps it in
inside one transaction, and VACUUMs. Nothing is re-embedded; Ollama is not used.

The run is all-or-nothing: if it is interrupted before the swap commits, the
database is unchanged. Searches keep working while it runs; index runs are
refused until it has finished. It needs free disk space of roughly twice the
compacted size and checks for it before starting.

Use --dry-run to see the figures without changing anything.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load("")
		if err != nil {
			return err
		}
		dbPath := cfg.ExpandedDBPath()
		if _, err := os.Stat(dbPath); err != nil {
			return fmt.Errorf("no database at %s", dbPath)
		}

		st, err := readCompactionStats(dbPath)
		if err != nil {
			return err
		}
		req := db.RequiredSpace(st, dbPath)
		printCompactionReport(st, req)

		if !st.NeedsVacuum() {
			fmt.Println("\nNothing to reclaim.")
			return nil
		}
		if compactDryRun {
			return nil
		}
		if err := db.CheckSpace(req, nil); err != nil {
			return err
		}
		if !compactYes && !confirm("\nCompact the database now?") {
			fmt.Println("Aborted.")
			return nil
		}

		// Ctrl-C cancels cleanly: the transaction rolls back and the
		// database is left as it was.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()

		// The progress lines below say what the log would; keep the log for
		// warnings unless -v asks for everything.
		if !verbose {
			slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
		}

		lastPhase := ""
		res, err := db.Compact(ctx, dbPath, db.CompactOptions{
			Progress: func(phase string, done, total int64) {
				if phase != lastPhase && lastPhase != "" {
					fmt.Println()
				}
				lastPhase = phase
				switch {
				case total > 0:
					fmt.Printf("\r  %-32s %9d / %d", phase, done, total)
				case phase == "vacuum":
					fmt.Print("  vacuum (rewrites the whole file)...")
				}
			},
		})
		if err != nil {
			return err
		}
		fmt.Printf("\nBefore:     %s\n", db.FormatBytes(res.Before.FileBytes))
		fmt.Printf("After:      %s\n", db.FormatBytes(res.After.FileBytes))
		fmt.Printf("Reclaimed:  %s in %s\n", db.FormatBytes(res.Before.FileBytes-res.After.FileBytes),
			res.Elapsed.Round(time.Second))
		return nil
	},
}

func init() {
	compactCmd.Flags().BoolVarP(&compactDryRun, "dry-run", "n", false,
		"Report live rows, dead share and the estimated saving without changing anything")
	compactCmd.Flags().BoolVarP(&compactYes, "yes", "y", false, "Skip confirmation")
	rootCmd.AddCommand(compactCmd)
}

func readCompactionStats(dbPath string) (db.CompactionStats, error) {
	conn, err := db.Open(dbPath)
	if err != nil {
		return db.CompactionStats{}, err
	}
	defer conn.Close()
	return db.GetCompactionStats(conn, dbPath)
}

func printCompactionReport(st db.CompactionStats, req db.SpaceRequirement) {
	fmt.Printf("Database file:      %s\n", db.FormatBytes(st.FileBytes))
	fmt.Printf("Live vectors:       %d\n", st.LiveRows)
	fmt.Printf("Allocated slots:    %d (%d per chunk)\n", st.AllocatedSlots, st.ChunkSize)
	fmt.Printf("Dead slots:         %d (%.1f%%)\n", st.DeadSlots, st.DeadShare()*100)
	fmt.Printf("Free pages:         %d\n", st.FreelistPages)
	fmt.Printf("Estimated saving:   %s\n", db.FormatBytes(st.EstReclaimBytes))
	fmt.Printf("Estimated size:     %s\n", db.FormatBytes(st.EstAfterBytes))
	free, err := db.FreeSpace(req.DBDir)
	if err == nil {
		fmt.Printf("Free space needed:  %s in %s (%s available)\n", db.FormatBytes(req.DBBytes), req.DBDir, db.FormatBytes(free))
	}
	if req.TempBytes > 0 {
		if free, err := db.FreeSpace(req.TempDir); err == nil {
			fmt.Printf("                    %s in %s (%s available)\n", db.FormatBytes(req.TempBytes), req.TempDir, db.FormatBytes(free))
		}
	}
}

func confirm(prompt string) bool {
	fmt.Print(prompt + " [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}
