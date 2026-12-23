package maven

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

const LockfileFormatVersion = 2

type Lockfile struct {
	FormatVersion int                  `toml:"format_version"`
	InputHash     string               `toml:"input_hash"`
	Artifacts     map[string]LockEntry `toml:"artifacts"`
	Closures      map[string][]string  `toml:"closures"`
}

// LockEntry is 100% machine-independent (never stores absolute user paths!) so smie.lock
// can be committed cleanly across macOS developers, Linux AX42, worktrees, and CI.
type LockEntry struct {
	Version   string   `toml:"version"`
	SHA256    string   `toml:"sha256,omitempty"`
	Packaging string   `toml:"packaging,omitempty"` // "pom" for POM-only artifacts; empty for standard JARs
	Deps      []string `toml:"deps,omitempty"`
}

func ComputeInputHash(roots []string, boms []string, repos []string) string {
	h := sha256.New()
	r := append([]string{}, roots...)
	b := append([]string{}, boms...)
	rp := append([]string{}, repos...)
	sort.Strings(r)
	sort.Strings(b)
	sort.Strings(rp)
	h.Write([]byte("v2\n"))
	h.Write([]byte("roots:" + strings.Join(r, ",") + "\n"))
	h.Write([]byte("boms:" + strings.Join(b, ",") + "\n"))
	h.Write([]byte("repos:" + strings.Join(rp, ",") + "\n"))
	return hex.EncodeToString(h.Sum(nil))
}

func LoadLockfile(rootDir string) (*Lockfile, error) {
	path := filepath.Join(rootDir, "smie.lock")
	var lf Lockfile
	if _, err := toml.DecodeFile(path, &lf); err != nil {
		return nil, err
	}
	if lf.FormatVersion != LockfileFormatVersion {
		return nil, fmt.Errorf("outdated lockfile format %d (want %d)", lf.FormatVersion, LockfileFormatVersion)
	}
	return &lf, nil
}

func SaveLockfile(rootDir string, inputHash string, artifacts map[string]*ResolvedArtifact, closures map[string][]string) error {
	lf := Lockfile{
		FormatVersion: LockfileFormatVersion,
		InputHash:     inputHash,
		Artifacts:     make(map[string]LockEntry, len(artifacts)),
		Closures:      make(map[string][]string, len(closures)),
	}
	for ga, art := range artifacts {
		deps := append([]string{}, art.Deps...)
		sort.Strings(deps)
		pkg := ""
		if art.Path == "" {
			pkg = "pom"
		}
		lf.Artifacts[ga] = LockEntry{
			Version:   art.Coord.Version,
			SHA256:    art.SHA256,
			Packaging: pkg,
			Deps:      deps,
		}
	}
	for root, cls := range closures {
		sorted := append([]string{}, cls...)
		sort.Strings(sorted)
		lf.Closures[root] = sorted
	}
	path := filepath.Join(rootDir, "smie.lock")
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	enc := toml.NewEncoder(f)
	if err := enc.Encode(lf); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// ResolveWithLockfile resolves Maven dependencies using the portable, SHA-256-verified smie.lock
// when valid, or resolves via Maven and writes an updated portable smie.lock.
func ResolveWithLockfile(rootDir string, roots []string, boms []string, repos []string, refresh bool) (map[string]*ResolvedArtifact, map[string][]string, error) {
	if len(roots) == 0 {
		return map[string]*ResolvedArtifact{}, map[string][]string{}, nil
	}
	inputHash := ComputeInputHash(roots, boms, repos)
	resolver := NewResolver(repos)

	if !refresh {
		if lf, err := LoadLockfile(rootDir); err == nil && lf.InputHash == inputHash {
			artifacts, missing, err := hydrateFromLockfile(lf, resolver)
			if err == nil {
				if len(missing) > 0 {
					if err := downloadLockedMissing(missing, artifacts, resolver); err != nil {
						return nil, nil, err
					}
				}
				return artifacts, lf.Closures, nil
			}
		}
	}

	artifacts, closures, err := resolver.ResolveAll(roots, boms)
	if err != nil {
		return nil, nil, err
	}
	_ = SaveLockfile(rootDir, inputHash, artifacts, closures)
	return artifacts, closures, nil
}

type missingLockedArtifact struct {
	ga    string
	coord Coord
	entry LockEntry
}

func hydrateFromLockfile(lf *Lockfile, resolver *Resolver) (map[string]*ResolvedArtifact, []missingLockedArtifact, error) {
	artifacts := make(map[string]*ResolvedArtifact, len(lf.Artifacts))
	var missing []missingLockedArtifact
	for ga, entry := range lf.Artifacts {
		parts := strings.SplitN(ga, ":", 2)
		if len(parts) != 2 {
			return nil, nil, fmt.Errorf("invalid lockfile coordinate %q", ga)
		}
		c := Coord{Group: parts[0], Artifact: parts[1], Version: entry.Version}
		if entry.Packaging == "pom" {
			artifacts[ga] = &ResolvedArtifact{Coord: c, Deps: entry.Deps}
			continue
		}
		if p, ok := resolver.LocateLocalArtifact(c, "jar"); ok {
			artifacts[ga] = &ResolvedArtifact{
				Coord:  c,
				Path:   p,
				SHA256: entry.SHA256,
				Deps:   entry.Deps,
			}
			continue
		}
		missing = append(missing, missingLockedArtifact{ga: ga, coord: c, entry: entry})
	}
	return artifacts, missing, nil
}

func downloadLockedMissing(missing []missingLockedArtifact, artifacts map[string]*ResolvedArtifact, resolver *Resolver) error {
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	sem := make(chan struct{}, 16)
	for _, item := range missing {
		wg.Add(1)
		go func(m missingLockedArtifact) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p, h, err := resolver.EnsureArtifactVerified(m.coord, "jar", m.entry.SHA256)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			artifacts[m.ga] = &ResolvedArtifact{
				Coord:  m.coord,
				Path:   p,
				SHA256: h,
				Deps:   m.entry.Deps,
			}
		}(item)
	}
	wg.Wait()
	return firstErr
}

// VerifyLockfileChecksums checks every JAR listed in smie.lock against its on-disk SHA-256.
func VerifyLockfileChecksums(rootDir string, repos []string) (checked int, mismatches []string, err error) {
	lf, err := LoadLockfile(rootDir)
	if err != nil {
		return 0, nil, err
	}
	resolver := NewResolver(repos)
	for ga, entry := range lf.Artifacts {
		if entry.Packaging == "pom" || entry.SHA256 == "" {
			continue
		}
		parts := strings.SplitN(ga, ":", 2)
		if len(parts) != 2 {
			continue
		}
		c := Coord{Group: parts[0], Artifact: parts[1], Version: entry.Version}
		p, ok := resolver.LocateLocalArtifact(c, "jar")
		if !ok {
			mismatches = append(mismatches, fmt.Sprintf("%s:%s missing locally", ga, entry.Version))
			continue
		}
		actual, ok := fileSHA256IfExists(p)
		if !ok || actual != entry.SHA256 {
			mismatches = append(mismatches, fmt.Sprintf("%s:%s checksum mismatch (got %s, want %s)", ga, entry.Version, actual, entry.SHA256))
		}
		checked++
	}
	sort.Strings(mismatches)
	return checked, mismatches, nil
}
