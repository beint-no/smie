// Package library lets tests use the libraries of this repository as applications do.
package library

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/publish"
)

// Use packs a library as it would be published and returns the lines of [workspace] that use it.
// The version contains a hash of its sources, because the tests share a cache of downloads and a version never changes there.
func Use(t *testing.T, name string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../..", name)
	hash := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".smie" {
				return filepath.SkipDir
			}
			return nil
		}
		content, err := os.ReadFile(path)
		fmt.Fprintf(hash, "%s %d\n%s", strings.TrimPrefix(path, dir), len(content), content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	proj.Version += fmt.Sprintf("-%x", hash.Sum(nil)[:6])
	built, err := graph.Build(proj, graph.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !built.OK {
		for id, m := range built.Modules {
			t.Errorf("%s: %s %+v", id, m.Error, m.Diagnostics)
		}
		t.FailNow()
	}
	artifacts, err := publish.Artifacts(proj, built)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, a := range artifacts {
		for suffix, content := range a.Files {
			files["/"+a.Dir()+"/"+a.Coord.Artifact+"-"+a.Coord.Version+suffix] = content
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if content, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(content)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return strings.Join([]string{
		fmt.Sprintf("%s = %q", name, proj.Version),
		`kotlin = "2.5.20-Beta1"`,
		`ksp = "2.3.16"`,
		fmt.Sprintf("repositories = [%q, %q]", server.URL, "https://repo.maven.apache.org/maven2"),
	}, "\n") + "\n"
}
