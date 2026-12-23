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
			var sz int64
			var latest time.Time
			_ = filepath.WalkDir(p, func(fp string, de os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if info, err := de.Info(); err == nil {
					if !de.IsDir() {
						sz += info.Size()
					}
					if info.ModTime().After(latest) {
						latest = info.ModTime()
					}
				}
				return nil
			})
			entries = append(entries, casEntry{path: p, bytes: sz, mtime: latest})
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

// GC evicts oldest CAS entries until total size <= maxBytes (if > 0) and removes entries
// older than maxAge (if > 0).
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

	res := &GCResult{DryRun: dryRun, RemainingBytes: total}
	for _, e := range entries {
		evict := false
		if !cutoff.IsZero() && e.mtime.Before(cutoff) {
			evict = true
		}
		if maxBytes > 0 && res.RemainingBytes > maxBytes {
			evict = true
		}
		if !evict {
			continue
		}
		if !dryRun {
			_ = os.RemoveAll(e.path)
		}
		res.RemovedEntries++
		res.FreedBytes += e.bytes
		res.RemainingBytes -= e.bytes
	}
	return res, nil
}
