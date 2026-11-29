package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func bigRaw(n int) string { return strings.Repeat("x\n", n) }

func TestSpillRaw_WritesRecoverableFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(SpillDirEnv, dir)

	raw := "line1\nline2\nline3\n"
	path, lines, err := SpillRaw("go test ./...", raw)
	if err != nil {
		t.Fatalf("SpillRaw: %v", err)
	}
	if lines != 3 {
		t.Errorf("lines = %d, want 3", lines)
	}
	if filepath.Dir(path) != dir {
		t.Errorf("spilled outside ASK_SPILL_DIR: %q", path)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != raw {
		t.Errorf("recovered content = %q (err %v), want %q", got, err, raw)
	}
}

// MaybeSpill attaches the recovery path whenever the filter dropped a line
// the raw output had, at any size, and never for output it only reformatted.
func TestMaybeSpill_WhenTheFilterDroppedALine(t *testing.T) {
	t.Setenv(SpillDirEnv, t.TempDir())

	r := BashResult{Output: "go test: 5 passed"}
	MaybeSpill(&r, "go test", bigRaw(40_000))
	if r.RawPath == "" || r.RawLines != 40_000 {
		t.Errorf("a large summarized output must spill; got path=%q lines=%d", r.RawPath, r.RawLines)
	}

	var seq strings.Builder
	for i := 1; i <= 6000; i++ {
		fmt.Fprintf(&seq, "%d\n", i)
	}
	filtered, _ := ApplyBashFilter("seq 1 6000", seq.String(), 0)
	r = BashResult{Output: filtered}
	MaybeSpill(&r, "seq 1 6000", seq.String())
	if len(seq.String()) >= 30*1024 || r.RawPath == "" {
		t.Errorf("an output under 30 KB that lost lines to the line cap must spill; got %q", r.RawPath)
	}

	r = BashResult{Output: "make: ok"}
	MaybeSpill(&r, "make", "gcc -c a.c\ngcc -o a a.o\n")
	if r.RawPath == "" {
		t.Error("a small output collapsed to a summary must spill")
	}

	for _, c := range []struct{ raw, visible string }{
		{bigRaw(1000), bigRaw(1000)},
		{"\x1b[31mred\x1b[0m  \n\n\n\nnext\n", "red\n\nnext\n"},
		{"", ""},
	} {
		r = BashResult{Output: c.visible}
		MaybeSpill(&r, "cmd", c.raw)
		if r.RawPath != "" {
			t.Errorf("output only reformatted must not spill: raw %q visible %q", c.raw, c.visible)
		}
	}
}

func TestPruneSpills_RemovesOldFiles(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.txt")
	fresh := filepath.Join(dir, "fresh.txt")
	if err := os.WriteFile(old, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(old, aged, aged); err != nil {
		t.Fatal(err)
	}

	pruneSpills(dir, SpillPruneAge)

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old spill not pruned")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("fresh spill wrongly pruned: %v", err)
	}
}
