package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

type statEntry struct {
	Mtime int64  `json:"m"`
	Size  int64  `json:"s"`
	Hash  string `json:"h"`
}

// StatCache memoizes file SHA-256 hashes by (mtime_ns, size) so repeat builds across
// thousands of files (e.g. 5,000+ Kotlin files in reai) only issue stat() syscalls.
type StatCache struct {
	path     string
	mu       sync.RWMutex
	entries  map[string]statEntry
	dirCache map[string]string
	dirty    bool
}

func LoadStatCache(workspaceRoot string) *StatCache {
	p := filepath.Join(workspaceRoot, ".smie", "statcache.json")
	sc := &StatCache{
		path:     p,
		entries:  make(map[string]statEntry, 4096),
		dirCache: make(map[string]string, 128),
	}
	if data, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(data, &sc.entries)
	}
	return sc
}

func (sc *StatCache) Save() {
	if sc == nil {
		return
	}
	sc.mu.RLock()
	if !sc.dirty {
		sc.mu.RUnlock()
		return
	}
	data, err := json.Marshal(sc.entries)
	sc.mu.RUnlock()
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(sc.path), 0o755)
	tmp := sc.path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, sc.path)
	}
}

func (sc *StatCache) HashFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	mtime := info.ModTime().UnixNano()
	size := info.Size()

	if sc != nil {
		sc.mu.RLock()
		e, ok := sc.entries[path]
		sc.mu.RUnlock()
		if ok && e.Mtime == mtime && e.Size == size && e.Hash != "" {
			return e.Hash, nil
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))

	if sc != nil {
		sc.mu.Lock()
		sc.entries[path] = statEntry{Mtime: mtime, Size: size, Hash: sum}
		sc.dirty = true
		sc.mu.Unlock()
	}
	return sum, nil
}

// HashDir hashes every regular file under dir (memoized per build in StatCache).
func (sc *StatCache) HashDir(dir string) (string, error) {
	if sc != nil {
		sc.mu.RLock()
		if cached, ok := sc.dirCache[dir]; ok {
			sc.mu.RUnlock()
			return cached, nil
		}
		sc.mu.RUnlock()
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "empty", nil
	}
	var files []string
	err = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		rel, _ := filepath.Rel(dir, f)
		fh, err := sc.HashFile(f)
		if err != nil {
			return "", err
		}
		h.Write([]byte(filepath.ToSlash(rel)))
		h.Write([]byte{':'})
		h.Write([]byte(fh))
		h.Write([]byte{'\n'})
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sc != nil {
		sc.mu.Lock()
		sc.dirCache[dir] = sum
		sc.mu.Unlock()
	}
	return sum, nil
}

// ComputeKeyFast computes a deterministic SHA-256 cache key using StatCache.
func (sc *StatCache) ComputeKeyFast(components map[string]string, baseDir string, files []string) (string, error) {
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
		fh, err := sc.HashFile(rf.abs)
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
