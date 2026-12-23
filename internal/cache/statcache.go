package cache

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

const statCacheMagic = "SMH1"

type statEntry struct {
	Mtime int64
	Size  int64
	Hash  [32]byte
}

// StatCache memoizes file SHA-256 hashes by (mtime_ns, size) in a flat binary file
// (.smie/statcache.bin) that loads 6,000+ entries in < 0.5 ms.
type StatCache struct {
	path     string
	mu       sync.RWMutex
	entries  map[string]statEntry
	dirCache map[string]string
	dirty    bool
}

func LoadStatCache(workspaceRoot string) *StatCache {
	p := filepath.Join(workspaceRoot, ".smie", "statcache.bin")
	sc := &StatCache{
		path:     p,
		entries:  make(map[string]statEntry, 4096),
		dirCache: make(map[string]string, 128),
	}
	f, err := os.Open(p)
	if err != nil {
		return sc
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil || string(hdr[:4]) != statCacheMagic {
		return sc
	}
	count := binary.LittleEndian.Uint32(hdr[4:8])
	if count > 1_000_000 {
		return sc
	}
	sc.entries = make(map[string]statEntry, count)

	var lenBuf [2]byte
	var metaBuf [48]byte // 8 mtime + 8 size + 32 sha256
	pathBuf := make([]byte, 512)
	for i := uint32(0); i < count; i++ {
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			break
		}
		pLen := int(binary.LittleEndian.Uint16(lenBuf[:]))
		if pLen > len(pathBuf) {
			pathBuf = make([]byte, pLen)
		}
		if _, err := io.ReadFull(r, pathBuf[:pLen]); err != nil {
			break
		}
		if _, err := io.ReadFull(r, metaBuf[:]); err != nil {
			break
		}
		var e statEntry
		e.Mtime = int64(binary.LittleEndian.Uint64(metaBuf[0:8]))
		e.Size = int64(binary.LittleEndian.Uint64(metaBuf[8:16]))
		copy(e.Hash[:], metaBuf[16:48])
		sc.entries[string(pathBuf[:pLen])] = e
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
	snapshot := make(map[string]statEntry, len(sc.entries))
	for k, v := range sc.entries {
		snapshot[k] = v
	}
	sc.mu.RUnlock()

	_ = os.MkdirAll(filepath.Dir(sc.path), 0o755)
	tmp := sc.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	w := bufio.NewWriterSize(f, 64*1024)
	var hdr [8]byte
	copy(hdr[:4], statCacheMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(snapshot)))
	_, _ = w.Write(hdr[:])

	var lenBuf [2]byte
	var metaBuf [48]byte
	for p, e := range snapshot {
		if len(p) > 65535 {
			continue
		}
		binary.LittleEndian.PutUint16(lenBuf[:], uint16(len(p)))
		_, _ = w.Write(lenBuf[:])
		_, _ = w.WriteString(p)
		binary.LittleEndian.PutUint64(metaBuf[0:8], uint64(e.Mtime))
		binary.LittleEndian.PutUint64(metaBuf[8:16], uint64(e.Size))
		copy(metaBuf[16:48], e.Hash[:])
		_, _ = w.Write(metaBuf[:])
	}
	if w.Flush() == nil && f.Close() == nil {
		_ = os.Rename(tmp, sc.path)
	} else {
		f.Close()
		_ = os.Remove(tmp)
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
		if ok && e.Mtime == mtime && e.Size == size {
			return hex.EncodeToString(e.Hash[:]), nil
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
	var sum [32]byte
	copy(sum[:], h.Sum(nil))

	if sc != nil {
		sc.mu.Lock()
		sc.entries[path] = statEntry{Mtime: mtime, Size: size, Hash: sum}
		sc.dirty = true
		sc.mu.Unlock()
	}
	return hex.EncodeToString(sum[:]), nil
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
