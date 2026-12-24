package maven

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	central = "https://repo1.maven.org/maven2"
	// Google's copy of Maven Central. Central limits how much one address may download, which build servers run into.
	// New releases arrive here later, and a missing file is then downloaded from Central.
	centralMirror = "https://maven-central-eu.storage-download.googleapis.com/maven2"
)

// ClientName is sent to Maven repositories.
var ClientName = "smie"

// Resolver downloads Maven modules into SMIE_HOME/repo and resolves dependency graphs.
//
// ~/.m2 is never read: it may hold a local build published under a released version, which would make one machine
// build something different from every other. Files Gradle has already downloaded are reused when their checksum
// matches, so moving a project from Gradle does not download everything from Maven Central again.
type Resolver struct {
	Repos  []string
	Dir    string
	Gradle string // Gradle's download cache
	Client *http.Client

	metas sync.Map // GAV -> func() (*moduleMeta, error)
	boms  sync.Map // GAV -> func() (map[string]string, error)
	files sync.Map // path -> *sync.Mutex
	sem   chan struct{}

	pauseMu sync.Mutex
	pause   time.Time // no request starts before this, after a repository asked us to slow down
}

func NewResolver(repos []string) *Resolver {
	if len(repos) == 0 {
		repos = []string{central}
	}
	home, _ := os.UserHomeDir()
	return &Resolver{
		Repos:  repos,
		Gradle: filepath.Join(home, ".gradle", "caches", "modules-2", "files-2.1"),
		Dir:    filepath.Join(SmieHome(), "repo"),
		Client: &http.Client{
			Timeout:   5 * time.Minute,
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second, ForceAttemptHTTP2: true},
		},
		sem: make(chan struct{}, 8),
	}
}

// Request describes everything a workspace needs. Main and test dependencies share versions, so tests run against
// what ships. Every tool set is resolved on its own, so a compiler or processor can never change a shipped version.
type Request struct {
	Main  []string
	Test  []string
	Tools [][]string
	BOMs  []string
}

// Resolution is a resolved workspace: the module graph plus the versions selected for each scope.
type Resolution struct {
	Nodes     map[string]*Node             // group:artifact:version -> node
	Main      map[string]string            // group:artifact -> version
	Test      map[string]string            // test-only additions to Main
	Tools     map[string]map[string]string // ToolKey(roots) -> group:artifact -> version
	overrides map[string]*Artifact
}

type Node struct {
	Coord Coord
	Jars  map[string]*Jar // classifier ("" for the main JAR) -> file
	Deps  []Edge
}

type Jar struct {
	File   string
	SHA256 string
	Path   string
}

type Edge struct {
	GA               string
	Classifier       string
	Compile, Runtime bool
	NoJar            bool
	Exclude          []string
}

// Artifact is one JAR on a classpath.
type Artifact struct {
	Coord  Coord
	Path   string
	SHA256 string
}

func (a *Artifact) ID() string { return a.Coord.String() }

func ToolKey(roots []string) string {
	s := append([]string{}, roots...)
	sort.Strings(s)
	return strings.Join(s, " + ")
}

// ---------------------------------------------------------------------------------------------------------------
// Resolution

func (r *Resolver) Resolve(req Request) (*Resolution, error) {
	managed := map[string]string{}
	for _, b := range req.BOMs {
		c, err := ParseCoord(b)
		if err != nil {
			return nil, err
		}
		m, err := r.bom(c)
		if err != nil {
			return nil, fmt.Errorf("BOM %s: %w", b, err)
		}
		for ga, v := range m {
			if cur, ok := managed[ga]; !ok || CompareVersions(v, cur) > 0 {
				managed[ga] = v
			}
		}
	}

	res := &Resolution{Nodes: map[string]*Node{}, Tools: map[string]map[string]string{}}
	used := map[string]map[string]bool{} // GAV -> classifiers whose JAR is needed
	var err error
	if res.Main, err = r.selectVersions(req.Main, managed, managed, nil, used); err != nil {
		return nil, err
	}
	all, err := r.selectVersions(append(append([]string{}, req.Main...), req.Test...), managed, managed, res.Main, used)
	if err != nil {
		return nil, fmt.Errorf("test dependencies: %w", err)
	}
	res.Test = map[string]string{}
	for ga, v := range all {
		if _, ok := res.Main[ga]; !ok {
			res.Test[ga] = v
		}
	}
	for _, roots := range req.Tools {
		key := ToolKey(roots)
		if _, done := res.Tools[key]; done {
			continue
		}
		// BOMs only supply a version for tools that are declared without one.
		if res.Tools[key], err = r.selectVersions(roots, managed, nil, nil, used); err != nil {
			return nil, fmt.Errorf("tool %s: %w", key, err)
		}
	}
	return res, r.download(res, used)
}

type visit struct {
	ga      string
	exclude []string
}

type request struct {
	version string
	from    string
}

// selectVersions picks the highest requested version of every module reachable from roots, counting only requests
// made by the versions that were themselves selected. It walks the graph until nothing changes.
func (r *Resolver) selectVersions(roots []string, defaults, constraints, pinned map[string]string, used map[string]map[string]bool) (map[string]string, error) {
	rootCoords := make([]Coord, 0, len(roots))
	for _, s := range roots {
		c, err := ParseCoord(s)
		if err != nil {
			return nil, err
		}
		if c.Version == "" {
			if c.Version = defaults[c.GA()]; c.Version == "" {
				return nil, fmt.Errorf("%s has no version, and no BOM provides one", s)
			}
		}
		rootCoords = append(rootCoords, c)
	}

	selected := map[string]string{}
	for round := 0; ; round++ {
		if round > 200 {
			return nil, errors.New("dependency versions do not settle; pin the conflicting module in [dependencies]")
		}
		requests := map[string][]request{}
		ask := func(ga, version, from string) { requests[ga] = append(requests[ga], request{version, from}) }
		pick := func(ga string) string {
			if v, ok := pinned[ga]; ok {
				return v
			}
			best := constraints[ga]
			for _, q := range requests[ga] {
				if q.version != "" && (best == "" || CompareVersions(q.version, best) > 0) {
					best = q.version
				}
			}
			if v := selected[ga]; v != "" && best == "" {
				best = v
			}
			return best
		}

		seen := map[string][][]string{}
		reach := map[string]bool{}
		var frontier []visit
		for _, c := range rootCoords {
			ask(c.GA(), c.Version, "smie.toml")
			frontier = append(frontier, visit{ga: c.GA()})
		}
		soft := map[string][]request{} // constraints from modules in the graph
		appliedBOM := map[Coord]bool{}
		jars := map[string]map[string]bool{}
		needJar := func(ga, classifier string) {
			if jars[ga] == nil {
				jars[ga] = map[string]bool{}
			}
			jars[ga][classifier] = true
		}
		for _, c := range rootCoords {
			needJar(c.GA(), "")
		}
		for len(frontier) > 0 {
			var batch []Coord
			for _, v := range frontier {
				if ver := r.current(selected, v.ga, pick); ver != "" {
					batch = append(batch, gaCoord(v.ga, ver))
				}
			}
			r.prefetch(batch)
			var next []visit
			for _, v := range frontier {
				if !addVisit(seen, v.ga, v.exclude) {
					continue
				}
				reach[v.ga] = true
				ver := r.current(selected, v.ga, pick)
				if ver == "" {
					continue // reported below unless a constraint supplies the version
				}
				c := gaCoord(v.ga, ver)
				meta, err := r.meta(c)
				if err != nil {
					return nil, fmt.Errorf("%w (needed by %s)", err, requestedBy(requests[v.ga]))
				}
				for _, d := range meta.Deps {
					if excluded(d.GA(), v.exclude) {
						continue
					}
					ask(d.GA(), d.Version, c.String())
					if !d.NoJar {
						needJar(d.GA(), d.Classifier)
					}
					next = append(next, visit{ga: d.GA(), exclude: mergeExcludes(v.exclude, d.Exclude)})
				}
				for _, k := range meta.Constraints {
					soft[k.GA()] = append(soft[k.GA()], request{k.Version, c.String()})
				}
				for _, p := range meta.Platforms {
					if appliedBOM[p] {
						continue
					}
					appliedBOM[p] = true
					m, err := r.bom(p)
					if err != nil {
						return nil, fmt.Errorf("platform %s of %s: %w", p, c, err)
					}
					for ga, bv := range m {
						soft[ga] = append(soft[ga], request{bv, p.String()})
					}
				}
			}
			frontier = next
		}

		for ga, qs := range soft {
			if reach[ga] {
				requests[ga] = append(requests[ga], qs...)
			}
		}
		result := map[string]string{}
		changed := false
		for ga := range reach {
			v := pick(ga)
			if round > 50 && selected[ga] != "" && CompareVersions(selected[ga], v) > 0 {
				v = selected[ga] // two modules keep swapping versions: never go down again
			}
			if v == "" {
				return nil, fmt.Errorf("%s has no version (needed by %s)", ga, requestedBy(requests[ga]))
			}
			result[ga] = v
			changed = changed || selected[ga] != v
		}
		changed = changed || len(result) != len(selected)
		selected = result
		if !changed {
			for ga, cls := range jars {
				gav := gaCoord(ga, selected[ga]).String()
				if used[gav] == nil {
					used[gav] = map[string]bool{}
				}
				for cl := range cls {
					used[gav][cl] = true
				}
			}
			for ga, v := range selected {
				if gav := gaCoord(ga, v).String(); used[gav] == nil {
					used[gav] = map[string]bool{}
				}
			}
			return selected, nil
		}
	}
}

func (r *Resolver) current(selected map[string]string, ga string, pick func(string) string) string {
	if v := selected[ga]; v != "" {
		return v
	}
	return pick(ga)
}

func requestedBy(qs []request) string {
	var out []string
	seen := map[string]bool{}
	for _, q := range qs {
		if !seen[q.from] {
			seen[q.from] = true
			out = append(out, q.from)
		}
	}
	sort.Strings(out)
	if len(out) > 5 {
		out = append(out[:5], "…")
	}
	return strings.Join(out, ", ")
}

func gaCoord(ga, version string) Coord {
	g, a, _ := strings.Cut(ga, ":")
	return Coord{Group: g, Artifact: a, Version: version}
}

// addVisit records that ga was reached with these exclusions. It returns false when an earlier visit had no
// exclusion that this one lacks, because everything below was then already walked.
func addVisit(seen map[string][][]string, ga string, exclude []string) bool {
	for _, prev := range seen[ga] {
		if isSubset(prev, exclude) {
			return false
		}
	}
	seen[ga] = append(seen[ga], exclude)
	return true
}

func isSubset(sub, of []string) bool {
	for _, s := range sub {
		found := false
		for _, o := range of {
			if s == o {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func mergeExcludes(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := append([]string{}, a...)
	for _, x := range b {
		if !isSubset([]string{x}, out) {
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

func excluded(ga string, rules []string) bool {
	if len(rules) == 0 {
		return false
	}
	g, a, _ := strings.Cut(ga, ":")
	for _, rule := range rules {
		rg, ra, _ := strings.Cut(rule, ":")
		if (rg == "*" || rg == g) && (ra == "" || ra == "*" || ra == a) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------------------------
// Classpaths

type Scope int

const (
	Compile Scope = iota
	Runtime
)

// Classpath returns the JARs reachable from roots in breadth-first order. Exclusions prune the graph, so what only an
// excluded module needs is left out too. versions is Main, or one entry of Tools; Test additions apply when test is set.
func (res *Resolution) Classpath(roots []string, scope Scope, exclude []string, test bool) ([]*Artifact, error) {
	return res.walk(roots, scope, exclude, func(ga string) string {
		if v := res.Main[ga]; v != "" || !test {
			return v
		}
		return res.Test[ga]
	})
}

// ToolClasspath returns the runtime classpath of one tool set of the Request.
func (res *Resolution) ToolClasspath(roots ...string) ([]*Artifact, error) {
	versions, ok := res.Tools[ToolKey(roots)]
	if !ok {
		return nil, fmt.Errorf("tool %s is not in smie.lock", ToolKey(roots))
	}
	return res.walk(roots, Runtime, nil, func(ga string) string { return versions[ga] })
}

func (res *Resolution) walk(roots []string, scope Scope, exclude []string, version func(string) string) ([]*Artifact, error) {
	type item struct {
		edge    Edge
		exclude []string
	}
	exclude = mergeExcludes(nil, exclude)
	var queue []item
	for _, s := range roots {
		c, err := ParseCoord(s)
		if err != nil {
			return nil, err
		}
		if !excluded(c.GA(), exclude) {
			queue = append(queue, item{Edge{GA: c.GA(), Compile: true, Runtime: true}, exclude})
		}
	}
	seen := map[string][][]string{}
	added := map[string]bool{}
	var out []*Artifact
	for ; len(queue) > 0; queue = queue[1:] {
		it := queue[0]
		ga := it.edge.GA
		v := version(ga)
		node := res.Nodes[ga+":"+v]
		if node == nil {
			return nil, fmt.Errorf("%s is not in smie.lock", ga)
		}
		if id := ga + "@" + it.edge.Classifier; !it.edge.NoJar && !added[id] {
			added[id] = true
			if o := res.overrides[ga]; o != nil && it.edge.Classifier == "" {
				out = append(out, o)
			} else if jar := node.Jars[it.edge.Classifier]; jar != nil {
				out = append(out, &Artifact{Coord: node.Coord, Path: jar.Path, SHA256: jar.SHA256})
			}
		}
		if !addVisit(seen, ga, it.exclude) {
			continue
		}
		for _, d := range node.Deps {
			if (scope == Compile && !d.Compile) || (scope == Runtime && !d.Runtime) || excluded(d.GA, it.exclude) {
				continue
			}
			queue = append(queue, item{d, mergeExcludes(it.exclude, d.Exclude)})
		}
	}
	return out, nil
}

// Override replaces the JAR of a module everywhere, for a library built from a local checkout.
func (res *Resolution) Override(ga, jarPath, sha string) {
	if res.overrides == nil {
		res.overrides = map[string]*Artifact{}
	}
	res.overrides[ga] = &Artifact{Coord: gaCoord(ga, "local"), Path: jarPath, SHA256: sha}
}

// Modules lists every group:artifact in any scope.
func (res *Resolution) Modules() []string {
	set := map[string]bool{}
	for _, n := range res.Nodes {
		set[n.Coord.GA()] = true
	}
	out := make([]string, 0, len(set))
	for ga := range set {
		out = append(out, ga)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------------------------------------------
// Metadata and files

func (r *Resolver) meta(c Coord) (*moduleMeta, error) {
	f, _ := r.metas.LoadOrStore(c.String(), sync.OnceValues(func() (*moduleMeta, error) {
		pom, hasGradleMetadata, err := r.loadPOM(c, 0)
		if err != nil {
			return nil, err
		}
		if hasGradleMetadata {
			path, _, err := r.ensureFile(c, c.fileName("", "module"))
			if err != nil {
				return nil, err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			if m, err := parseGradleModule(c, data); m != nil || err != nil {
				return m, err
			}
		}
		return pom.meta(), nil
	}))
	return f.(func() (*moduleMeta, error))()
}

// bom returns the versions a BOM manages.
func (r *Resolver) bom(c Coord) (map[string]string, error) {
	f, _ := r.boms.LoadOrStore(c.String(), sync.OnceValues(func() (map[string]string, error) {
		pom, _, err := r.loadPOM(c, 0)
		if err != nil {
			return nil, err
		}
		out := make(map[string]string, len(pom.managed))
		for ga, m := range pom.managed {
			if m.Version != "" {
				out[ga] = m.Version
			}
		}
		return out, nil
	}))
	return f.(func() (map[string]string, error))()
}

func (r *Resolver) prefetch(coords []Coord) {
	var wg sync.WaitGroup
	for _, c := range coords {
		wg.Go(func() { _, _ = r.meta(c) }) // errors surface when the module is visited
	}
	wg.Wait()
}

func (r *Resolver) download(res *Resolution, used map[string]map[string]bool) error {
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs []error
	for gav, classifiers := range used {
		wg.Go(func() {
			c, _ := ParseCoord(gav)
			meta, err := r.meta(c)
			node := &Node{Coord: c, Jars: map[string]*Jar{}}
			if err == nil {
				for _, d := range meta.Deps {
					node.Deps = append(node.Deps, Edge{GA: d.GA(), Classifier: d.Classifier, Compile: d.Compile, Runtime: d.Runtime, NoJar: d.NoJar, Exclude: mergeExcludes(nil, d.Exclude)})
				}
				for cl := range classifiers {
					if cl == "" && !meta.HasJar {
						continue
					}
					jar := &Jar{File: c.fileName(cl, "jar")}
					if cl == "" && meta.JarFile != "" {
						jar.File = meta.JarFile
					}
					if jar.Path, jar.SHA256, err = r.ensureFile(c, jar.File); err != nil {
						break
					}
					node.Jars[cl] = jar
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
			}
			res.Nodes[gav] = node
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (r *Resolver) localPath(c Coord, file string) string {
	return filepath.Join(r.Dir, filepath.FromSlash(c.dirPath()), filepath.Base(file))
}

// ensureFile returns the local path and SHA-256 of a repository file, downloading it when missing.
func (r *Resolver) ensureFile(c Coord, file string) (string, string, error) {
	dst := r.localPath(c, file)
	l, _ := r.files.LoadOrStore(dst, &sync.Mutex{})
	l.(*sync.Mutex).Lock()
	defer l.(*sync.Mutex).Unlock()
	if sum, err := fileSHA256(dst); err == nil {
		return dst, sum, nil
	}
	r.sem <- struct{}{}
	defer func() { <-r.sem }()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", "", err
	}
	if sum, ok := r.copyFromGradle(c, file, dst); ok {
		return dst, sum, nil
	}
	var lastErr error
	for _, repo := range sources(r.Repos) {
		url := repo + "/" + c.dirPath() + "/" + file
		sum, err := r.fetchRetrying(url, dst)
		if err == nil {
			return dst, sum, nil
		}
		lastErr = err
	}
	return "", "", fmt.Errorf("%s: %w", c, lastErr)
}

// sources returns where to download from. The mirror is not among the repositories of the workspace, because those are
// part of smie.lock, and its checksums hold for both.
func sources(repos []string) []string {
	var out []string
	for _, repo := range repos {
		if repo = strings.TrimRight(repo, "/"); repo == central {
			out = append(out, centralMirror)
		}
		out = append(out, repo)
	}
	return out
}

func (r *Resolver) fetchRetrying(url, dst string) (string, error) {
	var lastErr error
	for attempt := range 8 {
		r.waitForPause()
		sum, retry, err := r.fetch(url, dst, attempt)
		if err == nil {
			return sum, nil
		}
		lastErr = err
		if !retry {
			break
		}
		time.Sleep(min(time.Duration(250<<attempt)*time.Millisecond, 8*time.Second))
	}
	return "", lastErr
}

// copyFromGradle copies a file from Gradle's cache, where each file sits in a directory named after its SHA-1.
func (r *Resolver) copyFromGradle(c Coord, file, dst string) (string, bool) {
	matches, _ := filepath.Glob(filepath.Join(r.Gradle, c.Group, c.Artifact, c.Version, "*", filepath.Base(file)))
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		// Gradle drops leading zeros from the directory name.
		if s1 := sha1.Sum(data); strings.TrimLeft(hex.EncodeToString(s1[:]), "0") != strings.TrimLeft(filepath.Base(filepath.Dir(m)), "0") {
			continue
		}
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".copy-*")
		if err != nil {
			return "", false
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(data)
		if errors.Join(err, tmp.Chmod(0o644), tmp.Sync(), tmp.Close()) != nil || os.Rename(tmp.Name(), dst) != nil {
			return "", false
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]), true
	}
	return "", false
}

func (r *Resolver) waitForPause() {
	r.pauseMu.Lock()
	until := r.pause
	r.pauseMu.Unlock()
	time.Sleep(time.Until(until))
}

// slowDown makes every download wait: for as long as the server says, or longer on each attempt when it does not.
func (r *Resolver) slowDown(retryAfter string, attempt int) {
	wait := time.Duration(2<<attempt) * time.Second
	if s, err := strconv.Atoi(retryAfter); err == nil {
		wait = time.Duration(s) * time.Second
	}
	until := time.Now().Add(min(wait, 2*time.Minute))
	r.pauseMu.Lock()
	defer r.pauseMu.Unlock()
	if until.After(r.pause) {
		r.pause = until
	}
}

func (r *Resolver) fetch(url, dst string, attempt int) (sum string, retry bool, err error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", ClientName)
	resp, err := r.Client.Do(req)
	if err != nil {
		return "", true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		// A long wait is a refusal, not a burst limit. Report what the repository says and stop.
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 60 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
			return "", false, fmt.Errorf("%s refuses downloads for %d s: %s", resp.Request.URL.Host, s, strings.TrimSpace(string(msg)))
		}
		r.slowDown(resp.Header.Get("Retry-After"), attempt)
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode >= 500 || resp.StatusCode == 429, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".download-*")
	if err != nil {
		return "", false, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if err == nil && resp.ContentLength >= 0 && n != resp.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		tmp.Close()
		return "", true, fmt.Errorf("%s: %w", url, err)
	}
	// Files here are trusted by path afterwards, so make sure a crash cannot leave a truncated one behind.
	if err := errors.Join(tmp.Chmod(0o644), tmp.Sync(), tmp.Close()); err != nil {
		return "", false, err
	}
	return hex.EncodeToString(h.Sum(nil)), false, os.Rename(tmp.Name(), dst)
}

func fileSHA256(path string) (string, error) {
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

// latin1Reader decodes the few old POMs that are not UTF-8.
func latin1Reader(charset string, in io.Reader) (io.Reader, error) {
	switch strings.ToLower(charset) {
	case "utf-8", "us-ascii", "ascii":
		return in, nil
	case "iso-8859-1", "latin1", "windows-1252", "iso-8859-15":
		data, err := io.ReadAll(in)
		if err != nil {
			return nil, err
		}
		var sb strings.Builder
		for _, b := range data {
			sb.WriteRune(rune(b))
		}
		return strings.NewReader(sb.String()), nil
	}
	return nil, fmt.Errorf("unsupported POM encoding %q", charset)
}
