// Package testkit sets up workspaces for tests.
package testkit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/worker"
)

// Home gives a test its own SMIE_HOME. Downloads and compiled tools are shared between tests, since they never change.
// Tests that need it download from Maven Central, so -short skips them.
func Home(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("needs Maven Central")
	}
	home := t.TempDir()
	t.Setenv("SMIE_HOME", home)
	shared, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"repo", "tools"} {
		dir := filepath.Join(shared, "smie-tests", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { worker.StopAll() })
	return home
}

// Write creates files below dir, given as path and content.
func Write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
