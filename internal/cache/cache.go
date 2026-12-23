package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/beint-no/smie/internal/maven"
)

// Store manages the content-addressable build cache under ~/.smie/cache.
type Store struct {
	Dir string
}

func NewStore() *Store {
	return &Store{
		Dir: filepath.Join(maven.SmieHome(), "cache"),
	}
}

// EntryMeta records metadata about a cached build output for `smie explain`.
type EntryMeta struct {
	Key        string            `json:"key"`
	ModuleID   string            `json:"module_id"`
	ABISHA256  string            `json:"abi_sha256"`
	CreatedAt  time.Time         `json:"created_at"`
	Components map[string]string `json:"components"`
}

// ComputeKey computes a deterministic SHA-256 cache key from named components
// and a sorted list of source/resource files.
func ComputeKey(components map[string]string, files []string) (string, error) {
	h := sha256.New()
	keys := make([]string, 0, len(components))
	for k := range components {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(components[k]))
		h.Write([]byte{'\n'})
	}

	sortedFiles := append([]string{}, files...)
	sort.Strings(sortedFiles)
	for _, f := range sortedFiles {
		fh, err := hashFile(f)
		if err != nil {
			return "", err
		}
		h.Write([]byte(filepath.ToSlash(f)))
		h.Write([]byte{':'})
		h.Write([]byte(fh))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeKeyWithRelFiles hashes files using their relative path (so cache keys are
// portable across git worktrees!).
func ComputeKeyWithRelFiles(components map[string]string, baseDir string, files []string) (string, error) {
	h := sha256.New()
	keys := make([]string, 0, len(components))
	for k := range components {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(components[k]))
		h.Write([]byte{'\n'})
	}

	type relFile struct {
		rel string
		abs string
	}
	rfiles := make([]relFile, 0, len(files))
	for _, f := range files {
		rel, err := filepath.Rel(baseDir, f)
		if err != nil {
			rel = f
		}
		rfiles = append(rfiles, relFile{rel: filepath.ToSlash(rel), abs: f})
	}
	sort.Slice(rfiles, func(i, j int) bool {
		return rfiles[i].rel < rfiles[j].rel
	})
	for _, rf := range rfiles {
		fh, err := hashFile(rf.abs)
		if err != nil {
			return "", err
		}
		h.Write([]byte(rf.rel))
		h.Write([]byte{':'})
		h.Write([]byte(fh))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) JarPath(key string) string {
	return filepath.Join(s.Dir, key[:2], key, "output.jar")
}

func (s *Store) MetaPath(key string) string {
	return filepath.Join(s.Dir, key[:2], key, "meta.json")
}

func (s *Store) TestPassPath(key string) string {
	return filepath.Join(s.Dir, key[:2], key, "test.ok")
}

// GetJar checks if key is in the cache, copies it to destJar (skipped if destJar already has this key), and returns its ABI hash.
func (s *Store) GetJar(key, destJar string) (abiHash string, hit bool) {
	cachedJar := s.JarPath(key)
	if _, err := os.Stat(cachedJar); err != nil {
		return "", false
	}
	metaBytes, err := os.ReadFile(s.MetaPath(key))
	if err != nil {
		return "", false
	}
	var meta EntryMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return "", false
	}
	keyStamp := destJar + ".key"
	if cur, err := os.ReadFile(keyStamp); err == nil && string(cur) == key {
		if _, err := os.Stat(destJar); err == nil {
			return meta.ABISHA256, true
		}
	}
	if err := copyFile(cachedJar, destJar); err != nil {
		return "", false
	}
	_ = os.WriteFile(keyStamp, []byte(key), 0o644)
	return meta.ABISHA256, true
}

// PutJar stores destJar and its metadata atomically into the CAS cache.
func (s *Store) PutJar(key, moduleID, srcJar, abiHash string, components map[string]string) error {
	dir := filepath.Join(s.Dir, key[:2], key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := copyFile(srcJar, s.JarPath(key)); err != nil {
		return err
	}
	_ = os.WriteFile(srcJar+".key", []byte(key), 0o644)
	meta := EntryMeta{
		Key:        key,
		ModuleID:   moduleID,
		ABISHA256:  abiHash,
		CreatedAt:  time.Now().UTC(),
		Components: components,
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", s.MetaPath(key), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.MetaPath(key))
}

func (s *Store) HasTestPass(key string) bool {
	_, err := os.Stat(s.TestPassPath(key))
	return err == nil
}

func (s *Store) PutTestPass(key string, summary []byte) error {
	dir := filepath.Join(s.Dir, key[:2], key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(s.TestPassPath(key), summary, 0o644)
}

func (s *Store) GetTestPass(key string) ([]byte, bool) {
	b, err := os.ReadFile(s.TestPassPath(key))
	if err != nil {
		return nil, false
	}
	return b, true
}

// GetMeta reads the stored EntryMeta for a cached build key (used by `smie explain`).
func (s *Store) GetMeta(key string) (*EntryMeta, bool) {
	if len(key) < 2 {
		return nil, false
	}
	b, err := os.ReadFile(s.MetaPath(key))
	if err != nil {
		return nil, false
	}
	var m EntryMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, false
	}
	return &m, true
}

// BlobPath returns the CAS path for an arbitrary named blob (e.g. spring.components, check results).
func (s *Store) BlobPath(key, name string) string {
	return filepath.Join(s.Dir, key[:2], key, name)
}

func (s *Store) GetBlob(key, name, destPath string) bool {
	if len(key) < 2 {
		return false
	}
	src := s.BlobPath(key, name)
	if _, err := os.Stat(src); err != nil {
		return false
	}
	stamp := destPath + ".key"
	if cur, err := os.ReadFile(stamp); err == nil && string(cur) == key {
		if _, err := os.Stat(destPath); err == nil {
			return true
		}
	}
	if err := copyFile(src, destPath); err != nil {
		return false
	}
	_ = os.WriteFile(stamp, []byte(key), 0o644)
	return true
}

func (s *Store) PutBlob(key, name, srcPath string) error {
	if len(key) < 2 {
		return fmt.Errorf("invalid cache key")
	}
	dst := s.BlobPath(key, name)
	if err := copyFile(srcPath, dst); err != nil {
		return err
	}
	_ = os.WriteFile(srcPath+".key", []byte(key), 0o644)
	return nil
}

// DirPath returns the CAS directory path for cached generated trees (Vev, KSP2, generators).
func (s *Store) DirPath(key string) string {
	return filepath.Join(s.Dir, key[:2], key, "tree")
}

// GetDir restores a cached directory tree into destDir via APFS CoW / hardlinks (zero-I/O skip if stamp matches).
func (s *Store) GetDir(key, destDir string) bool {
	keyStamp := destDir + ".key"
	if cur, err := os.ReadFile(keyStamp); err == nil && string(cur) == key {
		if info, err := os.Stat(destDir); err == nil && info.IsDir() {
			return true
		}
	}
	srcDir := s.DirPath(key)
	marker := filepath.Join(s.Dir, key[:2], key, "tree.ok")
	if _, err := os.Stat(marker); err != nil {
		return false
	}
	_ = os.RemoveAll(destDir)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return false
	}
	err := filepath.WalkDir(srcDir, func(path string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		dst := filepath.Join(destDir, rel)
		if de.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		return copyFile(path, dst)
	})
	if err != nil {
		return false
	}
	_ = os.WriteFile(keyStamp, []byte(key), 0o644)
	return true
}

// PutDir stores srcDir into the CAS cache atomically via APFS CoW / hardlinks.
func (s *Store) PutDir(key, srcDir string) error {
	base := filepath.Join(s.Dir, key[:2], key)
	treeDir := filepath.Join(base, "tree")
	tmpDir := fmt.Sprintf("%s.tmp.%d", treeDir, time.Now().UnixNano())
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	err := filepath.WalkDir(srcDir, func(path string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		dst := filepath.Join(tmpDir, rel)
		if de.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		return copyFile(path, dst)
	})
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return err
	}
	_ = os.RemoveAll(treeDir)
	if err := os.Rename(tmpDir, treeDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return err
	}
	_ = os.WriteFile(srcDir+".key", []byte(key), 0o644)
	return os.WriteFile(filepath.Join(base, "tree.ok"), []byte("ok"), 0o644)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CowCopy copies src to dst using APFS clonefile on macOS (or hardlinks on Linux), with io.Copy fallback.
func CowCopy(src, dst string) error {
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return cowCopy(src, dst)
}

func copyFileFallback(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := fmt.Sprintf("%s.tmp.%d", dst, time.Now().UnixNano())
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// CollectFiles walks the given directories (relative to baseDir) and returns matching files.
func CollectFiles(baseDir string, dirs []string, exts []string) ([]string, error) {
	var out []string
	extSet := make(map[string]bool, len(exts))
	for _, e := range exts {
		extSet[strings.ToLower(e)] = true
	}
	for _, d := range dirs {
		absDir := filepath.Join(baseDir, d)
		info, err := os.Stat(absDir)
		if err != nil || !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(absDir, func(path string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			if len(extSet) == 0 || extSet[strings.ToLower(filepath.Ext(de.Name()))] {
				out = append(out, path)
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
