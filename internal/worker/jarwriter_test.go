package worker

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJarsHaveDirectoryEntries(t *testing.T) {
	dir := t.TempDir()
	res := filepath.Join(dir, "res")
	if err := os.MkdirAll(filepath.Join(res, "data", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"data/a.json", "data/deep/b.json"} {
		if err := os.WriteFile(filepath.Join(res, f), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	jar := filepath.Join(dir, "x.jar")
	if err := PackageJar(jar, nil, []string{res}, nil, nil, JarOptions{}); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(jar)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	want := "META-INF/ META-INF/MANIFEST.MF data/ data/a.json data/deep/ data/deep/b.json"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("entries = %s, want %s", got, want)
	}
}
