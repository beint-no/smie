// Package library lets tests use the libraries of this repository as applications do.
package library

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/publish"
)

// Every test has its own cache, so without this each one would compile the libraries again.
var (
	mu     sync.Mutex
	packed = map[string]struct {
		version string
		files   map[string][]byte
	}{}
)

// Use packs libraries as they would be published and returns the lines of [workspace] that use them. The versions
// contain a hash of the sources, because the tests share a cache of downloads and a version never changes there.
func Use(t *testing.T, names ...string) string {
	t.Helper()
	files := map[string][]byte{}
	var lines strings.Builder
	mu.Lock()
	defer mu.Unlock()
	for _, name := range names {
		p, ok := packed[name]
		if !ok {
			p.files = map[string][]byte{}
			p.version = pack(t, name, p.files)
			packed[name] = p
		}
		maps.Copy(files, p.files)
		lines.WriteString(fmt.Sprintf("%s = %q\n", name, p.version))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if content, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(content)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return lines.String() + fmt.Sprintf("repositories = [%q, %q]\n", server.URL, "https://repo1.maven.org/maven2")
}

// pack adds the files of a library's artifacts and returns its version.
func pack(t *testing.T, name string, files map[string][]byte) string {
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
	unlock, err := graph.LockWorktree(dir) // the tests of other packages run in other processes
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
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
	for _, a := range artifacts {
		for suffix, content := range a.Files {
			files["/"+a.Dir()+"/"+a.Coord.Artifact+"-"+a.Coord.Version+suffix] = content
		}
	}
	return proj.Version
}
