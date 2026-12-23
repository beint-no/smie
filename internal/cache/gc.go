package cache

import (
	"os"
	"path/filepath"
	"sort"
	"time"
)

type CacheStats struct {
	Dir        string    `json:"dir"`
	Entries    int       `json:"entries"`
	TotalBytes int64     `json:"total_bytes"`
	OldestAt   time.Time `json:"oldest_at,omitempty"`
	NewestAt   time.Time `json:"newest_at,omitempty"`
}

type GCResult struct {
	RemovedEntries int   `json:"removed_entries"`
	FreedBytes     int64 `json:"freed_bytes"`
	RemainingBytes int64 `json:"remaining_bytes"`
	DryRun         bool  `json:"dry_run"`
}

type casEntry struct {
	path  string
	bytes int64
	mtime time.Time
}

func (s *Store) scanEntries() ([]casEntry, error) {
	var entries []casEntry
	shards, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue
		}
		shardDir := filepath.Join(s.Dir, shard.Name())
		items, err := os.ReadDir(shardDir)
		if err != nil {
			continue
		}
		for _, item := range items {
			if !item.IsDir() {
				continue
			}
			p := filepath.Join(shardDir, item.Name())
			info, err := item.Info()
			if err != nil {
				continue
			}
			var sz int64
			_ = filepath.WalkDir(p, func(fp string, de os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if info, err := de.Info(); err == nil && !de.IsDir() {
					sz += info.Size()
				}
				return nil
			})
			entries = append(entries, casEntry{path: p, bytes: sz, mtime: info.ModTime()})
		}
	}
	return entries, nil
}

// Stats returns entry count, disk usage, and age range of the CAS cache.
func (s *Store) Stats() (*CacheStats, error) {
	entries, err := s.scanEntries()
	if err != nil {
		return nil, err
	}
	st := &CacheStats{Dir: s.Dir, Entries: len(entries)}
	for _, e := range entries {
		st.TotalBytes += e.bytes
		if st.OldestAt.IsZero() || (!e.mtime.IsZero() && e.mtime.Before(st.OldestAt)) {
			st.OldestAt = e.mtime
		}
		if e.mtime.After(st.NewestAt) {
			st.NewestAt = e.mtime
		}
	}
	return st, nil
}

// Entries used this recently may belong to a build that is still running.
const inUse = 2 * time.Hour

const (
	autoGCEvery    = 24 * time.Hour
	autoGCMaxBytes = 20 << 30
	autoGCMaxAge   = 14 * 24 * time.Hour
)

// AutoGC collects garbage once a day, so nobody has to think about the size of the cache.
func (s *Store) AutoGC() {
	stamp := filepath.Join(s.Dir, "last-gc")
	if info, err := os.Stat(stamp); err == nil && time.Since(info.ModTime()) < autoGCEvery {
		return
	}
	if os.MkdirAll(s.Dir, 0o755) != nil || os.WriteFile(stamp, nil, 0o644) != nil {
		return
	}
	_, _ = s.GC(autoGCMaxBytes, autoGCMaxAge, false)
}

// GC removes entries that have not been used for maxAge, and then the least recently used ones until the cache is no
// larger than maxBytes. Zero turns a limit off.
func (s *Store) GC(maxBytes int64, maxAge time.Duration, dryRun bool) (*GCResult, error) {
	entries, err := s.scanEntries()
	if err != nil {
		return nil, err
	}
	// Oldest first
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].mtime.Before(entries[j].mtime)
	})

	var total int64
	for _, e := range entries {
		total += e.bytes
	}
	cutoff := time.Time{}
	if maxAge > 0 {
		cutoff = time.Now().Add(-maxAge)
	}

	if !dryRun {
		leftovers, _ := filepath.Glob(filepath.Join(s.Dir, "tmp", "*"))
		for _, p := range leftovers {
			if info, err := os.Stat(p); err == nil && time.Since(info.ModTime()) > inUse {
				_ = os.RemoveAll(p)
			}
		}
	}
	res := &GCResult{DryRun: dryRun, RemainingBytes: total}
	for _, e := range entries {
		evict := false
		if !cutoff.IsZero() && e.mtime.Before(cutoff) {
			evict = true
		}
		if maxBytes > 0 && res.RemainingBytes > maxBytes {
			evict = true
		}
		if !evict || time.Since(e.mtime) < inUse {
			continue
		}
		if !dryRun {
			s.Drop(filepath.Base(e.path))
		}
		res.RemovedEntries++
		res.FreedBytes += e.bytes
		res.RemainingBytes -= e.bytes
	}
	return res, nil
}
