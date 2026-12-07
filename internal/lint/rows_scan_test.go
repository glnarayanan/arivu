package lint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoDiscardedRowScans(t *testing.T) {
	root := moduleRoot(t)
	var hits []Hit
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found, err := DiscardedRowScans(path, src)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}
		hits = append(hits, found...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		t.Error(hit)
	}
}

// The loop below is the captureAttempts body at 4bff235^, which returned blank
// attempt rows because a NULL retry_of_id failed the scan and the error was dropped.
func TestDiscardedRowScanCatchesBlankCaptureAttempt(t *testing.T) {
	src := []byte(`package bookmarks
func captureAttempts() {
	for rows.Next() {
		var id, retry, status, requested, final, engine, version, code, queued, started, finished string
		_ = rows.Scan(&id, &retry, &status, &requested, &final, &engine, &version, &code, &queued, &started, &finished)
	}
}
`)
	hits, err := DiscardedRowScans("artifacts.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("old captureAttempts scan: got %d hits, want 1 (%v)", len(hits), hits)
	}

	fixed := []byte(`package bookmarks
func captureAttempts() {
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
	}
}
`)
	hits, err = DiscardedRowScans("artifacts.go", fixed)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("checked rows.Scan was flagged: %v", hits)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
