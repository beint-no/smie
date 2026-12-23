package cache

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
)

const statCacheMagic = "SMH2"

// fileID is everything the file system says about a file's content without reading it. The change time catches edits
// that restore the modification time, and the inode catches files that were swapped.
type fileID struct {
	Mtime, Ctime, Size int64
	Inode              uint64
}

type statEntry struct {
	ID   fileID
	Hash [32]byte
}

// StatCache remembers file hashes between builds, so an unchanged file is never read again.
type StatCache struct {
	path string

	mu      sync.RWMutex
	entries map[string]statEntry
	used    map[string]bool
	dirs    map[string]string
	dirty   bool
}

func LoadStatCache(workspaceRoot string) *StatCache {
	sc := &StatCache{
		path:    filepath.Join(workspaceRoot, ".smie", "statcache.bin"),
		entries: map[string]statEntry{},
		used:    map[string]bool{},
		dirs:    map[string]string{},
	}
	data, err := os.ReadFile(sc.path)
	if err != nil || len(data) < 36 || string(data[:4]) != statCacheMagic {
		return sc
	}
	body := data[36:]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], data[4:36]) {
		return sc // truncated or damaged: start over
	}
	for r := bytes.NewReader(body); r.Len() > 0; {
		var n uint32
		var e statEntry
		if binary.Read(r, binary.LittleEndian, &n) != nil || int64(n) > int64(r.Len()) {
			break
		}
		path := make([]byte, n)
		var fixed [64]byte
		if _, err := io.ReadFull(r, path); err != nil {
			break
		}
		if _, err := io.ReadFull(r, fixed[:]); err != nil {
			break
		}
		e.ID = fileID{
			Mtime: int64(binary.LittleEndian.Uint64(fixed[0:])), Ctime: int64(binary.LittleEndian.Uint64(fixed[8:])),
			Size: int64(binary.LittleEndian.Uint64(fixed[16:])), Inode: binary.LittleEndian.Uint64(fixed[24:]),
		}
		copy(e.Hash[:], fixed[32:])
		sc.entries[string(path)] = e
	}
	return sc
}

func (sc *StatCache) Save() {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if !sc.dirty {
		return
	}
	var body bytes.Buffer
	for p, e := range sc.entries {
		if !sc.used[p] {
			if _, err := os.Lstat(p); err != nil {
				continue
			}
		}
		var fixed [68]byte
		binary.LittleEndian.PutUint32(fixed[0:], uint32(len(p)))
		body.Write(fixed[:4])
		body.WriteString(p)
		binary.LittleEndian.PutUint64(fixed[0:], uint64(e.ID.Mtime))
		binary.LittleEndian.PutUint64(fixed[8:], uint64(e.ID.Ctime))
		binary.LittleEndian.PutUint64(fixed[16:], uint64(e.ID.Size))
		binary.LittleEndian.PutUint64(fixed[24:], e.ID.Inode)
		copy(fixed[32:64], e.Hash[:])
		body.Write(fixed[:64])
	}
	_ = os.MkdirAll(filepath.Dir(sc.path), 0o755)
	tmp, err := os.CreateTemp(filepath.Dir(sc.path), "statcache-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriter(tmp)
	sum := sha256.Sum256(body.Bytes())
	_, _ = w.WriteString(statCacheMagic)
	_, _ = w.Write(sum[:])
	_, _ = w.Write(body.Bytes())
	if errors.Join(w.Flush(), tmp.Close()) == nil && os.Rename(tmp.Name(), sc.path) == nil {
		sc.dirty = false
	}
}

func identify(path string) (fileID, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileID{}, err
	}
	id := fileID{Mtime: info.ModTime().UnixNano(), Size: info.Size()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		id.Inode, id.Ctime = st.Ino, changeTime(st)
	}
	return id, nil
}

func (sc *StatCache) HashFile(path string) (string, error) {
	id, err := identify(path)
	if err != nil {
		return "", err
	}
	sc.mu.RLock()
	e, ok := sc.entries[path]
	sc.mu.RUnlock()
	if !ok || e.ID != id {
		sum, err := hashFile(path)
		if err != nil {
			return "", err
		}
		e = statEntry{ID: id, Hash: sum}
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.used[path] = true
	if !ok || sc.entries[path] != e {
		sc.entries[path] = e
		sc.dirty = true
	}
	return hex.EncodeToString(e.Hash[:]), nil
}

func hashFile(path string) (sum [32]byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// ErrChanged reports that inputs were edited while they were being compiled. The output then belongs to neither the
// old nor the new version, so it is neither stored nor used.
type ErrChanged struct{ Path string }

func (e ErrChanged) Error() string { return e.Path + " changed during the build; run it again" }

// CheckUnchanged returns ErrChanged when a file or a directory hashed with HashDir is no longer what it was.
func (sc *StatCache) CheckUnchanged(files []string, dirs ...string) error {
	for _, f := range files {
		id, err := identify(f)
		sc.mu.RLock()
		e, ok := sc.entries[f]
		sc.mu.RUnlock()
		if err != nil || !ok || e.ID != id {
			return ErrChanged{f}
		}
	}
	for _, d := range dirs {
		sc.mu.RLock()
		before, ok := sc.dirs[d]
		sc.mu.RUnlock()
		now, err := sc.hashDir(d)
		if err != nil || !ok || now != before {
			return ErrChanged{d}
		}
	}
	return nil
}

// HashDir hashes the names and contents of all files under dir, once per build. A missing directory is an error: a check
// of a directory that is not there would always pass.
func (sc *StatCache) HashDir(dir string) (string, error) {
	sc.mu.RLock()
	sum, ok := sc.dirs[dir]
	sc.mu.RUnlock()
	if ok {
		return sum, nil
	}
	sum, err := sc.hashDir(dir)
	if err != nil {
		return "", err
	}
	sc.mu.Lock()
	sc.dirs[dir] = sum
	sc.mu.Unlock()
	return sum, nil
}

func (sc *StatCache) hashDir(dir string) (string, error) {
	if info, err := os.Stat(dir); err != nil {
		return "", err
	} else if !info.IsDir() {
		return "", errors.New(dir + " is not a directory")
	}
	files, err := CollectFiles(dir, []string{"."}, nil)
	if err != nil {
		return "", err
	}
	return sc.ComputeKeyFast(nil, dir, files)
}

// HashPath hashes a file or a directory, which must exist.
func (sc *StatCache) HashPath(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return sc.HashDir(path)
	}
	return sc.HashFile(path)
}

// ComputeKeyFast hashes named components and files. File names are relative to baseDir, so worktrees share keys.
func (sc *StatCache) ComputeKeyFast(components map[string]string, baseDir string, files []string) (string, error) {
	h := sha256.New()
	write := func(s string) {
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		io.WriteString(h, s)
	}
	keys := make([]string, 0, len(components))
	for k := range components {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	write(Engine)
	for _, k := range keys {
		write(k)
		write(components[k])
	}
	type relFile struct{ rel, abs string }
	list := make([]relFile, 0, len(files))
	for _, f := range files {
		rel, err := filepath.Rel(baseDir, f)
		if err != nil {
			return "", err
		}
		list = append(list, relFile{filepath.ToSlash(rel), f})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].rel < list[j].rel })
	for _, f := range list {
		sum, err := sc.HashFile(f.abs)
		if errors.Is(err, fs.ErrNotExist) {
			return "", errors.New(f.abs + " disappeared during the build")
		}
		if err != nil {
			return "", err
		}
		write(f.rel)
		write(sum)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Key hashes labelled parts together with the engine.
func Key(parts ...string) string {
	h := sha256.New()
	for _, p := range append([]string{Engine}, parts...) {
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		io.WriteString(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NewKey starts a cache key that is built up piece by piece.
func NewKey() hash.Hash {
	h := sha256.New()
	io.WriteString(h, Engine+"\n")
	return h
}
