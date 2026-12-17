package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSyncedProjects(t *testing.T) {
	state, root := t.TempDir(), t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	if got := syncedProjects(root); got != nil {
		t.Fatalf("没有文件时: %v", got)
	}
	must(t, os.MkdirAll(filepath.Join(root, "app"), 0o755))
	must(t, os.WriteFile(filepath.Join(state, "synced-projects"), []byte("app\r\n\n../etc\n/etc\n.\ngone\n"), 0o600))
	if got := syncedProjects(root); !slices.Equal(got, []string{"app"}) {
		t.Fatalf("只该有 app: %v", got)
	}
}
