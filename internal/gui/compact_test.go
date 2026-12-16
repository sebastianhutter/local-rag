package gui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sebastianhutter/local-rag-go/internal/config"
	"github.com/sebastianhutter/local-rag-go/internal/db"
)

func TestCompactDecision(t *testing.T) {
	gc := config.GUIConfig{AutoCompactMinDeadPercent: 50, AutoCompactMinReclaimMB: 2048}
	const gb = int64(1) << 30
	tests := []struct {
		name     string
		dead     int64 // dead slots out of 1000
		reclaim  int64
		spaceErr error
		want     string // "" = compact; otherwise a substring of the reason
	}{
		{"both thresholds met", 730, 13 * gb, nil, ""},
		{"dead share too low", 300, 13 * gb, nil, "dead share"},
		{"too little to reclaim", 800, 1 * gb, nil, "reclaim"},
		{"not enough disk", 730, 13 * gb, fmt.Errorf("%w: x", db.ErrInsufficientSpace), "disk"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := db.CompactionStats{AllocatedSlots: 1000, DeadSlots: tt.dead, EstReclaimBytes: tt.reclaim}
			got := compactDecision(st, gc, tt.spaceErr)
			if tt.want == "" && got != "" {
				t.Fatalf("expected to compact, got %q", got)
			}
			if tt.want != "" && !strings.Contains(got, tt.want) {
				t.Fatalf("reason %q does not mention %q", got, tt.want)
			}
		})
	}

}
