package graph

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
)

// ApplyLocalOverrides builds any local composite override repositories declared in
// [overrides] (smie.toml, smie.local.toml, or --override group=../path) using the
// same shared worker and CAS cache, and substitutes their compiled JARs into the
// resolved Maven artifact map.
//
// Override key formats:
//   - "no.beint.vev"            -> matches any artifact in group "no.beint.vev" whose artifactId matches a module ID in the override repo
//   - "no.beint.vev:runtime"    -> matches the exact group:artifact
func ApplyLocalOverrides(
	proj *config.Project,
	deps *maven.Resolution,
	opts BuildOptions,
) error {
	if len(proj.Overrides) == 0 {
		return nil
	}

	// Group overrides by resolved checkout directory so each external repo builds once.
	type overrideTarget struct {
		dir      string
		patterns []string
	}
	byDir := make(map[string]*overrideTarget)
	keys := make([]string, 0, len(proj.Overrides))
	for k := range proj.Overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, pat := range keys {
		rawDir := proj.Overrides[pat]
		absDir := rawDir
		if !filepath.IsAbs(absDir) {
			absDir = filepath.Join(proj.RootDir, rawDir)
		}
		absDir = filepath.Clean(absDir)
		if _, err := os.Stat(filepath.Join(absDir, "smie.toml")); err != nil {
			return fmt.Errorf("override %q -> %s: missing smie.toml (run `smie import-gradle` in %s first)", pat, absDir, absDir)
		}
		ot, ok := byDir[absDir]
		if !ok {
			ot = &overrideTarget{dir: absDir}
			byDir[absDir] = ot
		}
		ot.patterns = append(ot.patterns, pat)
	}

	known := map[string]bool{}
	for _, ga := range deps.Modules() {
		known[ga] = true
	}

	// Determine which modules in each override repo match artifacts in `artifacts`
	for _, ot := range byDir {
		extProj, err := config.Load(ot.dir)
		if err != nil {
			return fmt.Errorf("load override project %s: %w", ot.dir, err)
		}
		// Prevent recursive self-overrides
		extProj.Overrides = nil

		// Map group:artifact -> external module ID
		gaToExtMod := make(map[string]string)
		var targetMods []string
		seenMod := make(map[string]bool)

		for _, ga := range deps.Modules() {
			parts := strings.SplitN(ga, ":", 2)
			if len(parts) != 2 {
				continue
			}
			grp, art := parts[0], parts[1]
			matched := false
			for _, pat := range ot.patterns {
				if pat == ga || pat == grp {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			// Match artifactId to module ID (exact or last segment)
			modID := ""
			if _, ok := extProj.Modules[art]; ok {
				modID = art
			} else {
				for _, id := range extProj.ModuleOrder {
					if id == art || strings.HasSuffix(id, ":"+art) || strings.ReplaceAll(id, ":", "-") == art {
						modID = id
						break
					}
				}
			}
			if modID != "" {
				gaToExtMod[ga] = modID
				if !seenMod[modID] {
					seenMod[modID] = true
					targetMods = append(targetMods, modID)
				}
			}
		}

		if len(targetMods) == 0 {
			continue
		}
		sort.Strings(targetMods)

		if ot.dir == proj.RootDir {
			return fmt.Errorf("override points at this workspace itself")
		}
		unlock, err := LockWorktree(ot.dir)
		if err != nil {
			return err
		}
		extRes, err := Build(extProj, BuildOptions{
			Targets: targetMods,
			Jobs:    opts.Jobs,
			NoCache: opts.NoCache,
			Lock:    opts.Lock,
		})
		unlock()
		if err != nil {
			return fmt.Errorf("build override %s: %w", ot.dir, err)
		}
		if !extRes.OK {
			return fmt.Errorf("override build failed in %s", ot.dir)
		}

		// Substitute compiled JARs + fresh SHA-256 hashes into artifacts map
		for ga, modID := range gaToExtMod {
			mr := extRes.Modules[modID]
			if mr == nil || mr.JarPath == "" {
				continue
			}
			jarPath := mr.CachedJarPath
			if jarPath == "" {
				jarPath = mr.JarPath
			}
			// The lockfile describes the released version. A dependency only the checkout has would be missing at run time.
			for _, c := range append(append([]string{}, extProj.Modules[modID].MavenDeps...), extProj.Modules[modID].RuntimeOnlyMaven...) {
				dep, err := maven.ParseCoord(c)
				if err != nil {
					return err
				}
				if !known[dep.GA()] {
					return fmt.Errorf("override %s: %s depends on %s, which this workspace does not have; add it to the dependencies while you use the override", ga, ot.dir, dep.GA())
				}
			}
			sha, err := hashFileSHA256(jarPath)
			if err != nil {
				return fmt.Errorf("hash override jar %s: %w", jarPath, err)
			}
			deps.Override(ga, jarPath, sha)
		}
	}
	return nil
}

// LockWorktree makes builds of one checkout take turns. They share .smie, so two at once would overwrite each other.
// Builds of different worktrees run at the same time.
func LockWorktree(root string) (unlock func(), err error) {
	path := filepath.Join(root, ".smie", "lock")
	unlock, ok, err := maven.TryLockFile(path)
	if err == nil && !ok {
		fmt.Fprintf(os.Stderr, "waiting for another smie in %s\n", root)
		unlock, err = maven.LockFile(path)
	}
	if err != nil {
		return nil, err
	}
	_ = os.RemoveAll(filepath.Join(root, ".smie", "tmp"))
	return unlock, nil
}

func hashFileSHA256(path string) (string, error) {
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
