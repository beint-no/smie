package maven

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

type Lockfile struct {
	InputHash string                `toml:"input_hash"`
	Artifacts map[string]LockEntry  `toml:"artifacts"`
	Closures  map[string][]string   `toml:"closures"`
}

type LockEntry struct {
	Version string   `toml:"version"`
	SHA256  string   `toml:"sha256"`
	Path    string   `toml:"path,omitempty"`
	Deps    []string `toml:"deps,omitempty"`
}

func ComputeInputHash(roots []string, boms []string, repos []string) string {
	h := sha256.New()
	r := append([]string{}, roots...)
	b := append([]string{}, boms...)
	rp := append([]string{}, repos...)
	sort.Strings(r)
	sort.Strings(b)
	sort.Strings(rp)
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
	return &lf, nil
}

func SaveLockfile(rootDir string, inputHash string, artifacts map[string]*ResolvedArtifact, closures map[string][]string) error {
	lf := Lockfile{
		InputHash: inputHash,
		Artifacts: make(map[string]LockEntry, len(artifacts)),
		Closures:  closures,
	}
	for ga, art := range artifacts {
		lf.Artifacts[ga] = LockEntry{
			Version: art.Coord.Version,
			SHA256:  art.SHA256,
			Path:    art.Path,
			Deps:    art.Deps,
		}
	}
	path := filepath.Join(rootDir, "smie.lock")
	tmp := fmt.Sprintf("%s.tmp", path)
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

// ResolveWithLockfile resolves Maven dependencies using smie.lock when valid,
// or resolves via Maven and updates smie.lock.
func ResolveWithLockfile(rootDir string, roots []string, boms []string, repos []string, refresh bool) (map[string]*ResolvedArtifact, map[string][]string, error) {
	if len(roots) == 0 {
		return map[string]*ResolvedArtifact{}, map[string][]string{}, nil
	}
	inputHash := ComputeInputHash(roots, boms, repos)
	resolver := NewResolver(repos)

	if !refresh {
		if lf, err := LoadLockfile(rootDir); err == nil && lf.InputHash == inputHash {
			// Verify all locked JARs exist locally
			allPresent := true
			artifacts := make(map[string]*ResolvedArtifact, len(lf.Artifacts))
			for ga, entry := range lf.Artifacts {
				parts := strings.SplitN(ga, ":", 2)
				if len(parts) != 2 {
					allPresent = false
					break
				}
				c := Coord{Group: parts[0], Artifact: parts[1], Version: entry.Version}
				if entry.Path == "" {
					// POM-only entry
					artifacts[ga] = &ResolvedArtifact{Coord: c, Deps: entry.Deps}
					continue
				}
				if _, err := os.Stat(entry.Path); err == nil {
					artifacts[ga] = &ResolvedArtifact{
						Coord:  c,
						Path:   entry.Path,
						SHA256: entry.SHA256,
						Deps:   entry.Deps,
					}
					continue
				}
				// Try re-locating or downloading
				p, h, err := resolver.EnsureArtifact(c, "jar")
				if err != nil {
					allPresent = false
					break
				}
				artifacts[ga] = &ResolvedArtifact{
					Coord:  c,
					Path:   p,
					SHA256: h,
					Deps:   entry.Deps,
				}
			}
			if allPresent {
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
