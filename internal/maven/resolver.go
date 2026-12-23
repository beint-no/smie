package maven

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ResolvedArtifact is a resolved Maven JAR with its local path and SHA-256.
type ResolvedArtifact struct {
	Coord  Coord
	Path   string
	SHA256 string
	Deps   []string // direct dependency GAs
}

// Resolver fetches and resolves Maven coordinates + transitive dependencies.
type Resolver struct {
	Repos      []string
	SmieRepo   string
	GradleRepo string
	M2Repo     string
	Client     *http.Client

	mu       sync.Mutex
	pomCache map[string]*parsedPOM
	inflight map[string]*sync.WaitGroup
}

type parsedPOM struct {
	Coord      Coord
	Packaging  string
	Props      map[string]string
	Managed    map[string]string // group:artifact -> version
	Deps       []resolvedDepDecl
}

type resolvedDepDecl struct {
	Coord      Coord
	Scope      string
	Exclusions map[string]bool
}

func NewResolver(repos []string) *Resolver {
	if len(repos) == 0 {
		repos = []string{"https://repo1.maven.org/maven2"}
	}
	home, _ := os.UserHomeDir()
	return &Resolver{
		Repos:      repos,
		SmieRepo:   filepath.Join(SmieHome(), "repo"),
		GradleRepo: filepath.Join(home, ".gradle", "caches", "modules-2", "files-2.1"),
		M2Repo:     filepath.Join(home, ".m2", "repository"),
		Client: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		pomCache: make(map[string]*parsedPOM),
		inflight: make(map[string]*sync.WaitGroup),
	}
}

// ResolveAll resolves a set of root Maven coordinates and BOMs, returning:
// - artifacts: map[GA]*ResolvedArtifact (highest version per GA)
// - closure: map[rootCoordString][]GA (transitive GAs for each requested root)
func (r *Resolver) ResolveAll(roots []string, boms []string) (map[string]*ResolvedArtifact, map[string][]string, error) {
	globalManaged := make(map[string]string)

	// Load BOMs in parallel first
	if len(boms) > 0 {
		type bomRes struct {
			managed map[string]string
			err     error
		}
		resCh := make(chan bomRes, len(boms))
		for _, b := range boms {
			go func(coordStr string) {
				c, err := ParseCoord(coordStr)
				if err != nil {
					resCh <- bomRes{err: err}
					return
				}
				pom, err := r.loadPOM(c, 0)
				if err != nil {
					resCh <- bomRes{err: fmt.Errorf("load BOM %s: %w", coordStr, err)}
					return
				}
				resCh <- bomRes{managed: pom.Managed}
			}(b)
		}
		for range boms {
			res := <-resCh
			if res.err != nil {
				return nil, nil, res.err
			}
			for k, v := range res.managed {
				if _, exists := globalManaged[k]; !exists {
					globalManaged[k] = v
				}
			}
		}
	}

	// BFS across all roots to build the full dependency graph
	type node struct {
		coord      Coord
		exclusions map[string]bool
	}

	selectedVer := make(map[string]string) // GA -> highest version
	rootClosures := make(map[string][]string)
	graphEdges := make(map[string][]string) // GA -> []GA

	for _, rootStr := range roots {
		c, err := ParseCoord(rootStr)
		if err != nil {
			return nil, nil, err
		}
		if c.Version == "" {
			if v, ok := globalManaged[c.GA()]; ok {
				c.Version = v
			} else {
				return nil, nil, fmt.Errorf("dependency %s has no version and is not in any BOM", rootStr)
			}
		}

		queue := []node{{coord: c, exclusions: map[string]bool{}}}
		visited := make(map[string]bool)
		var closure []string

		for len(queue) > 0 {
			// Batch-fetch all uncached POMs in the current BFS frontier in parallel
			var toFetch []Coord
			seenFetch := make(map[string]bool)
			for _, item := range queue {
				key := item.coord.String()
				if !seenFetch[key] {
					seenFetch[key] = true
					toFetch = append(toFetch, item.coord)
				}
			}
			r.prefetchPOMs(toFetch)

			var nextQueue []node
			for _, item := range queue {
				ga := item.coord.GA()
				if visited[ga] {
					continue
				}
				visited[ga] = true
				closure = append(closure, ga)

				if cur, ok := selectedVer[ga]; !ok || CompareVersions(item.coord.Version, cur) > 0 {
					selectedVer[ga] = item.coord.Version
				}

				pom, err := r.loadPOM(item.coord, 0)
				if err != nil {
					return nil, nil, fmt.Errorf("resolve %s: %w", item.coord, err)
				}

				var directGAs []string
				for _, dep := range pom.Deps {
					depGA := dep.Coord.GA()
					if item.exclusions[depGA] || item.exclusions[dep.Coord.Group+":*"] || item.exclusions["*:*"] || item.exclusions["*:"+dep.Coord.Artifact] {
						continue
					}
					if dep.Scope != "" && dep.Scope != "compile" && dep.Scope != "runtime" {
						continue
					}
					ver := dep.Coord.Version
					if ver == "" {
						if v, ok := pom.Managed[depGA]; ok {
							ver = v
						} else if v, ok := globalManaged[depGA]; ok {
							ver = v
						}
					}
					if ver == "" {
						continue
					}
					// Strip Maven version range brackets if simple single version e.g. [1.2.3]
					ver = strings.Trim(ver, "[]()")
					if idx := strings.Index(ver, ","); idx >= 0 {
						ver = strings.TrimSpace(ver[:idx])
						if ver == "" {
							continue
						}
					}
					depCoord := Coord{Group: dep.Coord.Group, Artifact: dep.Coord.Artifact, Version: ver}
					directGAs = append(directGAs, depGA)

					mergedExcl := make(map[string]bool, len(item.exclusions)+len(dep.Exclusions))
					for k, v := range item.exclusions {
						mergedExcl[k] = v
					}
					for k, v := range dep.Exclusions {
						mergedExcl[k] = v
					}
					nextQueue = append(nextQueue, node{coord: depCoord, exclusions: mergedExcl})
				}
				graphEdges[ga] = directGAs
			}
			queue = nextQueue
		}
		rootClosures[rootStr] = closure
	}

	// Download all selected JARs in parallel
	artifacts := make(map[string]*ResolvedArtifact, len(selectedVer))
	type jarRes struct {
		ga  string
		art *ResolvedArtifact
		err error
	}
	resCh := make(chan jarRes, len(selectedVer))
	sem := make(chan struct{}, 16)

	for ga, ver := range selectedVer {
		parts := strings.SplitN(ga, ":", 2)
		c := Coord{Group: parts[0], Artifact: parts[1], Version: ver}
		go func(ga string, c Coord) {
			sem <- struct{}{}
			defer func() { <-sem }()

			pom, err := r.loadPOM(c, 0)
			if err == nil && pom.Packaging == "pom" {
				// Pure POM-only artifact (e.g. starter-parent or aggregator); no JAR needed
				resCh <- jarRes{ga: ga, art: &ResolvedArtifact{Coord: c, Deps: graphEdges[ga]}}
				return
			}
			jarPath, hash, err := r.ensureArtifact(c, "jar")
			if err != nil {
				resCh <- jarRes{ga: ga, err: err}
				return
			}
			resCh <- jarRes{
				ga: ga,
				art: &ResolvedArtifact{
					Coord:  c,
					Path:   jarPath,
					SHA256: hash,
					Deps:   graphEdges[ga],
				},
			}
		}(ga, c)
	}

	for range selectedVer {
		res := <-resCh
		if res.err != nil {
			return nil, nil, res.err
		}
		artifacts[res.ga] = res.art
	}

	return artifacts, rootClosures, nil
}

func (r *Resolver) prefetchPOMs(coords []Coord) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, c := range coords {
		r.mu.Lock()
		_, cached := r.pomCache[c.String()]
		r.mu.Unlock()
		if cached {
			continue
		}
		wg.Add(1)
		go func(c Coord) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			_, _ = r.loadPOM(c, 0)
		}(c)
	}
	wg.Wait()
}

func (r *Resolver) loadPOM(c Coord, depth int) (*parsedPOM, error) {
	if depth > 12 {
		return nil, fmt.Errorf("POM inheritance depth exceeded for %s", c)
	}
	key := c.String()
	r.mu.Lock()
	if p, ok := r.pomCache[key]; ok {
		r.mu.Unlock()
		return p, nil
	}
	if wg, ok := r.inflight[key]; ok {
		r.mu.Unlock()
		wg.Wait()
		r.mu.Lock()
		p := r.pomCache[key]
		r.mu.Unlock()
		if p != nil {
			return p, nil
		}
	}
	wg := &sync.WaitGroup{}
	wg.Add(1)
	r.inflight[key] = wg
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.inflight, key)
		r.mu.Unlock()
		wg.Done()
	}()

	pomPath, _, err := r.ensureArtifact(c, "pom")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(pomPath)
	if err != nil {
		return nil, err
	}
	var raw xmlPOM
	if err := xml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse POM %s: %w", c, err)
	}

	props := make(map[string]string)
	managed := make(map[string]string)

	// Inherit from parent if present
	if raw.Parent != nil && raw.Parent.GroupID != "" && raw.Parent.ArtifactID != "" && raw.Parent.Version != "" {
		parentCoord := Coord{
			Group:    raw.Parent.GroupID,
			Artifact: raw.Parent.ArtifactID,
			Version:  raw.Parent.Version,
		}
		if parentPOM, err := r.loadPOM(parentCoord, depth+1); err == nil {
			for k, v := range parentPOM.Props {
				props[k] = v
			}
			for k, v := range parentPOM.Managed {
				managed[k] = v
			}
		}
		props["project.parent.groupId"] = raw.Parent.GroupID
		props["project.parent.artifactId"] = raw.Parent.ArtifactID
		props["project.parent.version"] = raw.Parent.Version
	}

	group := raw.GroupID
	if group == "" && raw.Parent != nil {
		group = raw.Parent.GroupID
	}
	version := raw.Version
	if version == "" && raw.Parent != nil {
		version = raw.Parent.Version
	}
	props["project.groupId"] = group
	props["project.artifactId"] = raw.ArtifactID
	props["project.version"] = version
	props["pom.groupId"] = group
	props["pom.artifactId"] = raw.ArtifactID
	props["pom.version"] = version

	for k, v := range raw.Properties.Entries {
		props[k] = v
	}
	// Resolve property-to-property references
	for i := 0; i < 3; i++ {
		for k, v := range props {
			props[k] = interpolate(v, props)
		}
	}

	// Prefetch any imported BOMs in parallel
	var bomCoords []Coord
	for _, dm := range raw.DependencyManagement {
		if dm.Scope == "import" && dm.Type == "pom" {
			dg := interpolate(dm.GroupID, props)
			da := interpolate(dm.ArtifactID, props)
			dv := interpolate(dm.Version, props)
			if dg != "" && da != "" && dv != "" {
				bomCoords = append(bomCoords, Coord{Group: dg, Artifact: da, Version: dv})
			}
		}
	}
	if len(bomCoords) > 1 {
		r.prefetchPOMs(bomCoords)
	}

	// Process dependencyManagement (child direct entries override imported BOMs, which override parent)
	localManaged := make(map[string]string)
	for _, dm := range raw.DependencyManagement {
		dg := interpolate(dm.GroupID, props)
		da := interpolate(dm.ArtifactID, props)
		dv := interpolate(dm.Version, props)
		if dm.Scope == "import" && dm.Type == "pom" {
			continue
		}
		if dg != "" && da != "" && dv != "" {
			localManaged[dg+":"+da] = dv
		}
	}
	for _, bc := range bomCoords {
		if bomPOM, err := r.loadPOM(bc, depth+1); err == nil {
			for k, v := range bomPOM.Managed {
				if _, exists := localManaged[k]; !exists {
					localManaged[k] = v
				}
			}
		}
	}
	for k, v := range localManaged {
		managed[k] = v
	}

	var deps []resolvedDepDecl
	for _, d := range raw.Dependencies {
		if strings.EqualFold(strings.TrimSpace(d.Optional), "true") {
			continue
		}
		scope := strings.TrimSpace(d.Scope)
		if scope == "test" || scope == "provided" || scope == "system" {
			continue
		}
		dg := interpolate(d.GroupID, props)
		da := interpolate(d.ArtifactID, props)
		dv := interpolate(d.Version, props)
		if dg == "" || da == "" {
			continue
		}
		if dv == "" {
			dv = managed[dg+":"+da]
		}
		excl := make(map[string]bool)
		for _, ex := range d.Exclusions {
			eg := interpolate(ex.GroupID, props)
			ea := interpolate(ex.ArtifactID, props)
			excl[eg+":"+ea] = true
		}
		deps = append(deps, resolvedDepDecl{
			Coord:      Coord{Group: dg, Artifact: da, Version: dv},
			Scope:      scope,
			Exclusions: excl,
		})
	}

	parsed := &parsedPOM{
		Coord:     c,
		Packaging: strings.TrimSpace(raw.Packaging),
		Props:     props,
		Managed:   managed,
		Deps:      deps,
	}

	r.mu.Lock()
	r.pomCache[key] = parsed
	r.mu.Unlock()
	return parsed, nil
}

func interpolate(s string, props map[string]string) string {
	for i := 0; i < 4; i++ {
		start := strings.Index(s, "${")
		if start < 0 {
			return s
		}
		end := strings.Index(s[start+2:], "}")
		if end < 0 {
			return s
		}
		key := s[start+2 : start+2+end]
		val, ok := props[key]
		if !ok {
			return s
		}
		s = s[:start] + val + s[start+2+end+1:]
	}
	return s
}

// LocateLocalArtifact checks if a Maven artifact already exists in ~/.smie/repo,
// ~/.m2/repository, or ~/.gradle without hashing its contents (O(1) stat for fast lockfile hits).
func (r *Resolver) LocateLocalArtifact(c Coord, ext string) (string, bool) {
	rel := c.RepoPath(ext)
	smiePath := filepath.Join(r.SmieRepo, filepath.FromSlash(rel))
	if _, err := os.Stat(smiePath); err == nil {
		return smiePath, true
	}
	m2Path := filepath.Join(r.M2Repo, filepath.FromSlash(rel))
	if _, err := os.Stat(m2Path); err == nil {
		return m2Path, true
	}
	gradlePattern := filepath.Join(r.GradleRepo, c.Group, c.Artifact, c.Version, "*", fmt.Sprintf("%s-%s.%s", c.Artifact, c.Version, ext))
	if matches, err := filepath.Glob(gradlePattern); err == nil && len(matches) > 0 {
		return matches[0], true
	}
	return "", false
}

// EnsureArtifact returns the local path and sha256 of a Maven artifact, downloading if needed.
func (r *Resolver) EnsureArtifact(c Coord, ext string) (string, string, error) {
	return r.ensureArtifact(c, ext)
}

// EnsureArtifactVerified ensures the artifact exists locally and matches expectedSHA256
// (if non-empty) when freshly downloaded, preventing corrupted or tampered artifacts.
func (r *Resolver) EnsureArtifactVerified(c Coord, ext, expectedSHA256 string) (string, string, error) {
	p, actual, err := r.ensureArtifact(c, ext)
	if err != nil {
		return "", "", err
	}
	if expectedSHA256 != "" && actual != expectedSHA256 {
		return "", "", fmt.Errorf("SHA-256 mismatch for %s (%s): got %s, lockfile expects %s", c, p, actual, expectedSHA256)
	}
	return p, actual, nil
}

func (r *Resolver) ensureArtifact(c Coord, ext string) (string, string, error) {
	rel := c.RepoPath(ext)
	smiePath := filepath.Join(r.SmieRepo, filepath.FromSlash(rel))
	if hash, ok := fileSHA256IfExists(smiePath); ok {
		return smiePath, hash, nil
	}

	// Check local ~/.m2/repository
	m2Path := filepath.Join(r.M2Repo, filepath.FromSlash(rel))
	if hash, ok := fileSHA256IfExists(m2Path); ok {
		return m2Path, hash, nil
	}

	// Check local Gradle cache (~/.gradle/caches/modules-2/files-2.1/group/artifact/version/*/<artifact>-<version>.<ext>)
	gradlePattern := filepath.Join(r.GradleRepo, c.Group, c.Artifact, c.Version, "*", fmt.Sprintf("%s-%s.%s", c.Artifact, c.Version, ext))
	if matches, err := filepath.Glob(gradlePattern); err == nil && len(matches) > 0 {
		if hash, ok := fileSHA256IfExists(matches[0]); ok {
			return matches[0], hash, nil
		}
	}

	// Download from configured repositories
	if err := os.MkdirAll(filepath.Dir(smiePath), 0o755); err != nil {
		return "", "", err
	}
	var lastErr error
	for _, repo := range r.Repos {
		url := strings.TrimRight(repo, "/") + "/" + rel
		resp, err := r.Client.Get(url)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
			continue
		}

		tmpFile := fmt.Sprintf("%s.tmp.%d", smiePath, time.Now().UnixNano())
		f, err := os.Create(tmpFile)
		if err != nil {
			resp.Body.Close()
			return "", "", err
		}
		h := sha256.New()
		_, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
		resp.Body.Close()
		closeErr := f.Close()
		if copyErr != nil {
			os.Remove(tmpFile)
			lastErr = copyErr
			continue
		}
		if closeErr != nil {
			os.Remove(tmpFile)
			return "", "", closeErr
		}
		if err := os.Rename(tmpFile, smiePath); err != nil {
			os.Remove(tmpFile)
			return "", "", err
		}
		return smiePath, hex.EncodeToString(h.Sum(nil)), nil
	}
	return "", "", fmt.Errorf("failed to fetch %s (%s): %w", c, ext, lastErr)
}

func fileSHA256IfExists(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// CompareVersions compares two Maven version strings (returns >0 if a > b, <0 if a < b, 0 if equal).
func CompareVersions(a, b string) int {
	if a == b {
		return 0
	}
	pa := splitVer(a)
	pb := splitVer(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var sa, sb string
		if i < len(pa) {
			sa = pa[i]
		}
		if i < len(pb) {
			sb = pb[i]
		}
		na, errA := strconv.Atoi(sa)
		nb, errB := strconv.Atoi(sb)
		if errA == nil && errB == nil {
			if na != nb {
				if na > nb {
					return 1
				}
				return -1
			}
			continue
		}
		if sa != sb {
			if sa > sb {
				return 1
			}
			return -1
		}
	}
	return 0
}

func splitVer(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool {
		return r == '.' || r == '-' || r == '_'
	})
}
