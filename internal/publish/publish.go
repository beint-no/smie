// Package publish turns library modules into Maven artifacts and releases them on Maven Central.
package publish

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

// Artifact is everything published for one module. The keys of Files are what follows "artifact-version".
type Artifact struct {
	Coord maven.Coord
	Files map[string][]byte
}

// Dir is the artifact's directory in a Maven repository.
func (a Artifact) Dir() string {
	return path.Join(strings.ReplaceAll(a.Coord.Group, ".", "/"), a.Coord.Artifact, a.Coord.Version)
}

func (a Artifact) name(suffix string) string {
	return path.Join(a.Dir(), a.Coord.Artifact+"-"+a.Coord.Version+suffix)
}

// Artifacts creates the files of every module in [publish] from a finished build.
func Artifacts(proj *config.Project, build *graph.BuildResult) ([]Artifact, error) {
	var modules []*config.Module
	for _, id := range proj.ModuleOrder {
		if m := proj.Modules[id]; m.Published {
			modules = append(modules, m)
		}
	}
	if len(modules) == 0 {
		return nil, errors.New("nothing to publish: add the library modules to [publish] in smie.toml")
	}
	for _, m := range modules {
		for _, dep := range append(append([]string{}, m.ProjectDeps...), m.RuntimeProjectDeps...) {
			if !proj.Modules[dep].Published {
				return nil, fmt.Errorf("module %s is published but depends on %s, which is not", m.ID, dep)
			}
		}
	}
	out, errs := make([]Artifact, len(modules)), make([]error, len(modules))
	var wg sync.WaitGroup
	for i, m := range modules {
		wg.Go(func() {
			if out[i], errs[i] = artifact(proj, m, build); errs[i] != nil {
				errs[i] = fmt.Errorf("module %s: %w", m.ID, errs[i])
			}
		})
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

func artifact(proj *config.Project, m *config.Module, build *graph.BuildResult) (Artifact, error) {
	a := Artifact{
		Coord: maven.Coord{Group: proj.Group, Artifact: proj.ArtifactID(m), Version: proj.Version},
		Files: map[string][]byte{},
	}
	res := build.Modules[m.ID]
	if res == nil || res.JarPath == "" {
		return a, errors.New("has nothing to publish")
	}
	var err error
	if a.Files[".jar"], err = os.ReadFile(res.JarPath); err != nil {
		return a, err
	}
	kotlin, err := cache.CollectFiles(m.Dir, m.SrcDirs, []string{".kt"})
	if err != nil {
		return a, err
	}
	java, err := cache.CollectFiles(m.Dir, m.SrcDirs, []string{".java"})
	if err != nil {
		return a, err
	}
	if a.Files["-sources.jar"], err = sources(proj, m); err != nil {
		return a, err
	}
	if a.Files["-javadoc.jar"], err = javadoc(proj, m, build, java, len(kotlin) > 0); err != nil {
		return a, err
	}
	a.Files[".pom"], err = pom(proj, m, a.Coord, build.Deps, len(kotlin) > 0)
	return a, err
}

// files collects files for a JAR by their path in it. The first file to claim a path wins.
type files map[string]string

func (f files) add(from, prefix string) error {
	info, err := os.Stat(from)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		f.claim(prefix, from)
		return nil
	}
	return filepath.WalkDir(from, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, err := filepath.Rel(from, p)
		f.claim(path.Join(prefix, filepath.ToSlash(rel)), p)
		return err
	})
}

func (f files) claim(name, from string) {
	if _, taken := f[name]; !taken {
		f[name] = from
	}
}

func (f files) jar() ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(entry("META-INF/MANIFEST.MF"))
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, "Manifest-Version: 1.0\nCreated-By: smie\n\n"); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(f)) {
		data, err := os.ReadFile(f[name])
		if err != nil {
			return nil, err
		}
		if err := write(zw, name, data); err != nil {
			return nil, err
		}
	}
	err = zw.Close() // writes the directory of the ZIP, so the bytes are read after it
	return buf.Bytes(), err
}

func entry(name string) *zip.FileHeader {
	return &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func write(zw *zip.Writer, name string, data []byte) error {
	w, err := zw.CreateHeader(entry(name))
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func (f files) licence(proj *config.Project) error {
	return errors.Join(
		f.add(filepath.Join(proj.RootDir, "LICENSE"), "META-INF/LICENSE"),
		f.add(filepath.Join(proj.RootDir, "NOTICE"), "META-INF/NOTICE"),
	)
}

func sources(proj *config.Project, m *config.Module) ([]byte, error) {
	f := files{}
	for _, dir := range append(append([]string{}, m.SrcDirs...), m.ResourceDirs...) {
		if err := f.add(filepath.Join(m.Dir, dir), ""); err != nil {
			return nil, err
		}
	}
	if m.Publish != nil {
		for _, from := range slices.Sorted(maps.Keys(m.Publish.SourcePaths)) {
			full := proj.Path(m, from)
			if _, err := os.Stat(full); err != nil {
				return nil, fmt.Errorf("source_paths: %w", err)
			}
			if err := f.add(full, m.Publish.SourcePaths[from]); err != nil {
				return nil, err
			}
		}
	}
	if err := f.licence(proj); err != nil {
		return nil, err
	}
	return f.jar()
}

// javadoc documents Java modules. Maven Central wants the JAR for Kotlin modules too, where it only has the licence.
func javadoc(proj *config.Project, m *config.Module, build *graph.BuildResult, java []string, kotlin bool) ([]byte, error) {
	f := files{}
	if err := f.licence(proj); err != nil {
		return nil, err
	}
	if len(java) == 0 || kotlin {
		return f.jar()
	}
	jdk, err := worker.FindJDK()
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	cp, _, _, _, err := graph.ComputeClasspath(proj, m, build.Modules, &mu, build.Deps, "compile")
	if err != nil {
		return nil, err
	}
	tmp, err := graph.TempDir(proj, "javadoc")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	pathFlag := "-classpath"
	for _, j := range java {
		if filepath.Base(j) == "module-info.java" {
			pathFlag = "--module-path"
		}
	}
	out := filepath.Join(tmp, "out")
	args := []string{"-d", out, "-quiet", "-notimestamp", "-encoding", "UTF-8", "-Xdoclint:all,-missing", "--release", config.JVMTarget}
	if len(cp) > 0 {
		args = append(args, pathFlag, strings.Join(cp, string(os.PathListSeparator)))
	}
	if msg, err := exec.Command(jdk.Tool("javadoc"), append(args, java...)...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("javadoc: %w\n%s", err, msg)
	}
	if err := f.add(out, ""); err != nil {
		return nil, err
	}
	return f.jar()
}

// repository writes the artifacts in the layout of a Maven repository, with the checksums and signatures Central requires.
func repository(artifacts []Artifact, sign func([]byte) ([]byte, error), add func(name string, data []byte) error) error {
	for _, a := range artifacts {
		all := maps.Clone(a.Files)
		if sign != nil {
			for suffix, data := range a.Files {
				sig, err := sign(data)
				if err != nil {
					return err
				}
				all[suffix+".asc"] = sig
			}
		}
		for _, suffix := range slices.Sorted(maps.Keys(all)) {
			if err := add(a.name(suffix), all[suffix]); err != nil {
				return err
			}
			for _, sum := range []struct {
				ext string
				new func() hash.Hash
			}{{".md5", md5.New}, {".sha1", sha1.New}, {".sha256", sha256.New}, {".sha512", sha512.New}} {
				h := sum.new()
				h.Write(all[suffix])
				if err := add(a.name(suffix+sum.ext), []byte(hex.EncodeToString(h.Sum(nil)))); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Bundle writes the ZIP the Maven Central Portal accepts, which is a Maven repository of its own.
func Bundle(artifacts []Artifact, key *Key, out string) error {
	var sign func([]byte) ([]byte, error)
	if key != nil {
		sign = key.Sign
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	err := repository(artifacts, sign, func(name string, data []byte) error { return write(zw, name, data) })
	if err := errors.Join(err, zw.Close(), os.MkdirAll(filepath.Dir(out), 0o755)); err != nil {
		return err
	}
	return os.WriteFile(out, buf.Bytes(), 0o644)
}

// Local installs the artifacts in ~/.m2/repository, for consumers that build with Maven or Gradle. Smie never reads
// that directory; `--override group=../path` builds against a local checkout instead.
func Local(artifacts []Artifact) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return repository(artifacts, nil, func(name string, data []byte) error {
		file := filepath.Join(home, ".m2", "repository", filepath.FromSlash(name))
		return errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, data, 0o644))
	})
}
