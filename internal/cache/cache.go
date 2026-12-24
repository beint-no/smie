// Package cache stores build outputs by the hash of their inputs, shared by every worktree of a user.
package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/beint-no/smie/internal/maven"
)

// Engine identifies the code that turns inputs into outputs. It is part of every key, so a new Smie, worker or JDK
// never reuses what an older one produced.
var Engine = "dev"

// Store is the cache under SMIE_HOME/cache. An entry is a directory that is prepared aside and renamed into place, so
// it is either complete or absent. Its files are read-only: on Linux they are hard-linked into worktrees.
type Store struct {
	Dir       string
	overwrite bool
}

// Overwrite returns a store that replaces existing entries when on is set, for builds that must not trust the cache.
func (s *Store) Overwrite(on bool) *Store { return &Store{Dir: s.Dir, overwrite: on || s.overwrite} }

func NewStore() *Store { return &Store{Dir: filepath.Join(maven.SmieHome(), "cache")} }

// EntryMeta describes a cached module for `smie explain`.
type EntryMeta struct {
	Key        string            `json:"key"`
	ModuleID   string            `json:"module_id"`
	ABISHA256  string            `json:"abi_sha256"`
	CreatedAt  time.Time         `json:"created_at"`
	Components map[string]string `json:"components"`
}

func (s *Store) entry(key string) string { return filepath.Join(s.Dir, key[:2], key) }

func (s *Store) JarPath(key string) string { return filepath.Join(s.entry(key), "output.jar") }

// put builds an entry in a temporary directory and publishes it. An existing entry stays, because others may be reading
// it. To overwrite one that differs, the two change places in one step, so that the entry is never missing.
func (s *Store) put(key string, fill func(dir string) error) error {
	dst := s.entry(key)
	if _, err := os.Stat(dst); err == nil && !s.overwrite {
		return nil
	}
	tmpRoot := filepath.Join(s.Dir, "tmp")
	if err := errors.Join(os.MkdirAll(tmpRoot, 0o755), os.MkdirAll(filepath.Dir(dst), 0o755)); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(tmpRoot, "put-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := errors.Join(os.Chmod(tmp, 0o755), fill(tmp)); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		if _, statErr := os.Stat(dst); statErr != nil {
			return err
		}
		if s.overwrite && !SameFiles(tmp, dst, "meta.json") {
			return exchange(tmp, dst)
		}
	}
	return nil
}

// SameFiles reports whether two directories hold the same files, apart from those with a name in ignore.
func SameFiles(a, b string, ignore ...string) bool {
	list := func(dir string) (map[string]string, error) {
		files := map[string]string{}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || slices.Contains(ignore, d.Name()) {
				return err
			}
			rel, err := filepath.Rel(dir, path)
			files[rel] = path
			return err
		})
		return files, err
	}
	left, errA := list(a)
	right, errB := list(b)
	if errA != nil || errB != nil || len(left) != len(right) {
		return false
	}
	for rel, path := range left {
		x, errX := os.ReadFile(path)
		y, errY := os.ReadFile(filepath.Join(b, rel))
		if errX != nil || errY != nil || !bytes.Equal(x, y) {
			return false
		}
	}
	return true
}

// hit reports whether an entry exists and records its use for garbage collection.
func (s *Store) hit(key string) bool {
	dir := s.entry(key)
	info, err := os.Stat(dir)
	if err != nil {
		return false
	}
	if now := time.Now(); now.Sub(info.ModTime()) > time.Hour {
		_ = os.Chtimes(dir, now, now)
	}
	return true
}

// Drop removes an entry.
func (s *Store) Drop(key string) {
	tmpRoot := filepath.Join(s.Dir, "tmp")
	_ = os.MkdirAll(tmpRoot, 0o755)
	aside := filepath.Join(tmpRoot, fmt.Sprintf("drop-%s-%d", key[:12], time.Now().UnixNano()))
	if os.Rename(s.entry(key), aside) == nil {
		_ = os.RemoveAll(aside)
	}
}

// GetJar puts a cached module JAR at destJar and returns its ABI hash.
func (s *Store) GetJar(key, destJar string) (abiHash string, ok bool) {
	if !s.hit(key) {
		return "", false
	}
	meta, ok := s.GetMeta(key)
	if !ok || s.materialize(key, s.JarPath(key), destJar) != nil {
		return "", false
	}
	return meta.ABISHA256, true
}

func (s *Store) PutJar(key, moduleID, srcJar, abiHash string, components map[string]string) error {
	return s.put(key, func(dir string) error {
		meta := EntryMeta{Key: key, ModuleID: moduleID, ABISHA256: abiHash, CreatedAt: time.Now().UTC(), Components: components}
		data, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return err
		}
		return errors.Join(store(srcJar, filepath.Join(dir, "output.jar")), os.WriteFile(filepath.Join(dir, "meta.json"), data, 0o444))
	})
}

func (s *Store) GetMeta(key string) (*EntryMeta, bool) {
	if len(key) < 2 {
		return nil, false
	}
	var m EntryMeta
	b, err := os.ReadFile(filepath.Join(s.entry(key), "meta.json"))
	if err != nil || json.Unmarshal(b, &m) != nil {
		return nil, false
	}
	return &m, true
}

// GetResult returns the stored summary of a check or test run that passed.
func (s *Store) GetResult(key string) ([]byte, bool) {
	if !s.hit(key) {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(s.entry(key), "result"))
	return b, err == nil
}

func (s *Store) PutResult(key string, summary []byte) error {
	return s.put(key, func(dir string) error { return os.WriteFile(filepath.Join(dir, "result"), summary, 0o444) })
}

// Passed reports whether a check with this key has passed before.
func (s *Store) Passed(key string) bool { _, ok := s.GetResult(key); return ok }

func (s *Store) PutPassed(key string) error { return s.PutResult(key, nil) }

func (s *Store) GetBlob(key, destPath string) bool {
	return s.hit(key) && s.materialize(key, filepath.Join(s.entry(key), "blob"), destPath) == nil
}

func (s *Store) PutBlob(key, srcPath string) error {
	return s.put(key, func(dir string) error { return store(srcPath, filepath.Join(dir, "blob")) })
}

// Blob returns the path of a cached file inside the store, creating it first when it is missing.
func (s *Store) Blob(key string, create func(path string) error) (string, error) {
	path := filepath.Join(s.entry(key), "blob")
	if s.hit(key) {
		return path, nil
	}
	err := s.put(key, func(dir string) error {
		tmp := filepath.Join(dir, "blob")
		return errors.Join(create(tmp), os.Chmod(tmp, 0o444))
	})
	return path, err
}

// GetDir replaces destDir with a cached directory tree.
func (s *Store) GetDir(key, destDir string) bool {
	if !s.hit(key) {
		return false
	}
	stamp := stampPath(destDir)
	if cur, err := os.ReadFile(stamp); err == nil && string(cur) == key {
		if info, err := os.Stat(destDir); err == nil && info.IsDir() {
			return true
		}
	}
	return ResetDir(destDir) == nil && copyTree(filepath.Join(s.entry(key), "tree"), destDir) == nil && os.WriteFile(stamp, []byte(key), 0o644) == nil
}

// Publish stores a freshly generated tree and moves it to destDir. With replace it overwrites what the cache held.
func (s *Store) Publish(key, tmpDir, destDir string, replace bool) error {
	if err := s.Overwrite(replace).put(key, func(dir string) error { return copyTree(tmpDir, filepath.Join(dir, "tree")) }); err != nil {
		return err
	}
	if err := ResetDir(destDir); err != nil {
		return err
	}
	return errors.Join(os.Remove(destDir), os.Rename(tmpDir, destDir), os.WriteFile(stampPath(destDir), []byte(key), 0o644))
}

// ResetDir empties a generated directory. Its stamp goes first: an interrupted build must never leave a stamp that
// vouches for a directory with something else in it.
func ResetDir(dir string) error {
	if err := os.Remove(stampPath(dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

func stampPath(path string) string { return path + ".key" }

// A fresh build can replace the output without touching its stamp. Include the identity of the copy we made,
// omitting ctime because another worktree hard-linking the same cached file changes it.
func fileStamp(key, path string) (string, error) {
	id, err := identify(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %d %d %d", key, id.Inode, id.Size, id.Mtime), nil
}

// materialize copies a cached file to dst unless its stamp says it is already there.
func (s *Store) materialize(key, src, dst string) error {
	stamp := stampPath(dst)
	if cur, err := os.ReadFile(stamp); err == nil {
		if want, err := fileStamp(key, dst); err == nil && string(cur) == want {
			return nil
		}
	}
	if err := os.Remove(stamp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := Copy(src, dst); err != nil {
		return err
	}
	value, err := fileStamp(key, dst)
	if err != nil {
		return err
	}
	return os.WriteFile(stamp, []byte(value), 0o644)
}

func store(src, dst string) error {
	if err := Copy(src, dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o444)
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if de.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		return store(path, filepath.Join(dst, rel))
	})
}

// Copy makes dst a copy-on-write clone of src where the file system supports it, and otherwise a hard link or a plain
// copy. dst is replaced atomically, so readers see the old file or the new one.
func Copy(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d-%d", dst, os.Getpid(), time.Now().UnixNano())
	defer os.Remove(tmp)
	if clone(src, tmp) != nil {
		if err := copyBytes(src, tmp); err != nil {
			return err
		}
	}
	return os.Rename(tmp, dst)
}

// CopySource is Copy for a file that belongs to the user. It never makes a hard link, through which a change to the copy
// would reach the original.
func CopySource(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return copyBytes(src, dst)
}

func copyBytes(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// CollectFiles returns the files under the given directories of baseDir, optionally by extension. A directory that
// does not exist has no files; any other problem is an error.
func CollectFiles(baseDir string, dirs []string, exts []string) ([]string, error) {
	var out []string
	for _, d := range dirs {
		root := filepath.Join(baseDir, d)
		if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, de fs.DirEntry, err error) error {
			if err != nil || de.IsDir() || de.Name() == ".DS_Store" {
				return err
			}
			if len(exts) == 0 {
				out = append(out, path)
			}
			for _, e := range exts {
				if strings.EqualFold(e, filepath.Ext(path)) {
					out = append(out, path)
					break
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}
