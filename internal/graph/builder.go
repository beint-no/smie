package graph

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/beint-no/smie/internal/abi"
	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

type BuildOptions struct {
	Targets     []string // empty = all modules
	Jobs        int
	RefreshLock bool
	NoCache     bool
	IncludeTest bool
}

type ModuleResult struct {
	ID          string              `json:"id"`
	Status      string              `json:"status"` // "cached", "built", "empty", "failed"
	DurationMs  int64               `json:"duration_ms"`
	CacheKey    string              `json:"cache_key,omitempty"`
	ABISHA256   string              `json:"abi_sha256,omitempty"`
	JarPath     string              `json:"jar_path,omitempty"`
	TestJarPath string              `json:"test_jar_path,omitempty"`
	Diagnostics []worker.Diagnostic `json:"diagnostics,omitempty"`
	Error       string              `json:"error,omitempty"`
}

type BuildResult struct {
	OK          bool                     `json:"ok"`
	DurationMs  int64                    `json:"duration_ms"`
	ResolveMs   int64                    `json:"resolve_ms"`
	Built       int                      `json:"built"`
	Cached      int                      `json:"cached"`
	Failed      int                      `json:"failed"`
	Modules     map[string]*ModuleResult `json:"modules"`
	ModuleOrder []string                 `json:"module_order"`
	Artifacts   map[string]*maven.ResolvedArtifact `json:"-"`
	Closures    map[string][]string      `json:"-"`
}

// Build compiles the requested target modules (and their transitive dependencies) in parallel.
func Build(proj *config.Project, opts BuildOptions) (*BuildResult, error) {
	start := time.Now()
	if opts.Jobs <= 0 {
		opts.Jobs = 4
	}

	targetOrder, err := resolveSubgraph(proj, opts.Targets)
	if err != nil {
		return nil, err
	}

	// Collect all Maven roots across the subgraph + kotlin-stdlib + compiler plugins
	resStart := time.Now()
	rootSet := make(map[string]bool)
	stdlibCoord := "org.jetbrains.kotlin:kotlin-stdlib:" + proj.Kotlin
	rootSet[stdlibCoord] = true

	pluginCoords := map[string]string{}
	for _, id := range targetOrder {
		m := proj.Modules[id]
		for _, c := range m.MavenDeps {
			rootSet[c] = true
		}
		for _, c := range m.MavenAPIDeps {
			rootSet[c] = true
		}
		for _, c := range m.CompileOnlyMaven {
			rootSet[c] = true
		}
		for _, c := range m.RuntimeOnlyMaven {
			rootSet[c] = true
		}
		if opts.IncludeTest {
			for _, c := range m.TestMavenDeps {
				rootSet[c] = true
			}
		}
		for _, p := range m.Plugins {
			if coord, ok := pluginArtifactCoord(p, proj.Kotlin); ok {
				pluginCoords[p] = coord
				rootSet[coord] = true
			}
		}
	}

	var roots []string
	for r := range rootSet {
		roots = append(roots, r)
	}
	sort.Strings(roots)

	artifacts, closures, err := maven.ResolveWithLockfile(proj.RootDir, roots, proj.BOMs, proj.Repositories, opts.RefreshLock)
	if err != nil {
		return nil, fmt.Errorf("dependency resolution: %w", err)
	}
	resolveMs := time.Since(resStart).Milliseconds()

	store := cache.NewStore()
	pool := worker.NewPool(proj.Kotlin, proj.Repositories, opts.Jobs)
	defer pool.Close()

	// Build DAG dependencies within targetOrder
	inDegree := make(map[string]int, len(targetOrder))
	dependents := make(map[string][]string, len(targetOrder))
	inSubgraph := make(map[string]bool, len(targetOrder))
	for _, id := range targetOrder {
		inSubgraph[id] = true
	}
	for _, id := range targetOrder {
		m := proj.Modules[id]
		seen := make(map[string]bool)
		for _, dep := range m.ProjectDeps {
			if inSubgraph[dep] && !seen[dep] {
				seen[dep] = true
				inDegree[id]++
				dependents[dep] = append(dependents[dep], id)
			}
		}
	}

	results := make(map[string]*ModuleResult, len(targetOrder))
	var mu sync.Mutex
	var failedAny bool

	readyCh := make(chan string, len(targetOrder))
	doneCh := make(chan string, len(targetOrder))

	for _, id := range targetOrder {
		if inDegree[id] == 0 {
			readyCh <- id
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < opts.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range readyCh {
				mu.Lock()
				abort := failedAny
				mu.Unlock()

				var res *ModuleResult
				if abort {
					res = &ModuleResult{ID: id, Status: "skipped"}
				} else {
					res = buildSingleModule(proj, proj.Modules[id], results, &mu, artifacts, closures, pluginCoords, store, pool, opts)
				}

				mu.Lock()
				results[id] = res
				if res.Status == "failed" {
					failedAny = true
				}
				mu.Unlock()
				doneCh <- id
			}
		}()
	}

	completed := 0
	for completed < len(targetOrder) {
		finishedID := <-doneCh
		completed++
		for _, nextID := range dependents[finishedID] {
			inDegree[nextID]--
			if inDegree[nextID] == 0 {
				readyCh <- nextID
			}
		}
	}
	close(readyCh)
	wg.Wait()

	out := &BuildResult{
		OK:          !failedAny,
		DurationMs:  time.Since(start).Milliseconds(),
		ResolveMs:   resolveMs,
		Modules:     results,
		ModuleOrder: targetOrder,
		Artifacts:   artifacts,
		Closures:    closures,
	}
	for _, r := range results {
		switch r.Status {
		case "built":
			out.Built++
		case "cached":
			out.Cached++
		case "failed":
			out.Failed++
		}
	}
	return out, nil
}

func buildSingleModule(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	pluginCoords map[string]string,
	store *cache.Store,
	pool *worker.Pool,
	opts BuildOptions,
) *ModuleResult {
	mStart := time.Now()

	ktFiles, err := cache.CollectFiles(m.Dir, m.SrcDirs, []string{".kt"})
	if err != nil {
		return &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(mStart).Milliseconds()}
	}
	javaFiles, err := cache.CollectFiles(m.Dir, m.SrcDirs, []string{".java"})
	if err != nil {
		return &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(mStart).Milliseconds()}
	}
	resFiles, err := cache.CollectFiles(m.Dir, m.ResourceDirs, nil)
	if err != nil {
		return &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(mStart).Milliseconds()}
	}

	outJar := filepath.Join(proj.RootDir, ".smie", "out", safeName(m.ID)+".jar")

	// Compute classpath (Maven + upstream project JARs + upstream ABI hashes)
	cpJars, abiInputs, mavenHashes := ComputeClasspath(proj, m, results, mu, artifacts, closures, false)

	// Add Kotlin plugin args if configured
	ktArgs := append([]string{}, m.KotlinArgs...)
	for _, p := range m.Plugins {
		if coord, ok := pluginCoords[p]; ok {
			if c, err := maven.ParseCoord(coord); err == nil {
				if art, ok := artifacts[c.GA()]; ok && art.Path != "" {
					ktArgs = append(ktArgs, "-Xplugin="+art.Path)
					mavenHashes[coord] = art.SHA256
				}
			}
		}
	}

	if len(ktFiles) == 0 && len(javaFiles) == 0 && len(resFiles) == 0 {
		return &ModuleResult{
			ID:         m.ID,
			Status:     "empty",
			DurationMs: time.Since(mStart).Milliseconds(),
		}
	}

	components := map[string]string{
		"module":      m.ID,
		"kotlin":      proj.Kotlin,
		"jvm":         proj.JVM,
		"main":        m.Main,
		"kotlin_args": strings.Join(ktArgs, "|"),
		"javac_args":  strings.Join(m.JavacArgs, "|"),
		"plugins":     strings.Join(m.Plugins, "|"),
		"abi_inputs":  abiInputs,
		"maven_deps":  mavenHashesString(mavenHashes),
	}

	allFiles := make([]string, 0, len(ktFiles)+len(javaFiles)+len(resFiles))
	allFiles = append(allFiles, ktFiles...)
	allFiles = append(allFiles, javaFiles...)
	allFiles = append(allFiles, resFiles...)

	key, err := cache.ComputeKeyWithRelFiles(components, m.Dir, allFiles)
	if err != nil {
		return &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(mStart).Milliseconds()}
	}

	if !opts.NoCache {
		if abiHash, hit := store.GetJar(key, outJar); hit {
			return &ModuleResult{
				ID:         m.ID,
				Status:     "cached",
				CacheKey:   key,
				ABISHA256:  abiHash,
				JarPath:    outJar,
				DurationMs: time.Since(mStart).Milliseconds(),
			}
		}
	}

	classesDir := filepath.Join(proj.RootDir, ".smie", "classes", safeName(m.ID))
	_ = os.RemoveAll(classesDir)
	if err := os.MkdirAll(classesDir, 0o755); err != nil {
		return &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(mStart).Milliseconds()}
	}

	if len(ktFiles) > 0 || len(javaFiles) > 0 {
		resp, err := pool.Compile(worker.CompileRequest{
			KtFiles:    ktFiles,
			JavaFiles:  javaFiles,
			Classpath:  cpJars,
			KotlinArgs: ktArgs,
			JavacArgs:  m.JavacArgs,
			OutDir:     classesDir,
			JVMTarget:  proj.JVM,
			ModuleName: safeName(m.ID),
		})
		if err != nil {
			return &ModuleResult{
				ID:         m.ID,
				Status:     "failed",
				Error:      err.Error(),
				DurationMs: time.Since(mStart).Milliseconds(),
			}
		}
		if !resp.OK {
			errMsg := resp.Error
			if errMsg == "" {
				errMsg = "compilation failed"
			}
			return &ModuleResult{
				ID:          m.ID,
				Status:      "failed",
				Error:       errMsg,
				Diagnostics: resp.Diagnostics,
				DurationMs:  time.Since(mStart).Milliseconds(),
			}
		}
	}

	var absResDirs []string
	for _, rd := range m.ResourceDirs {
		absResDirs = append(absResDirs, filepath.Join(m.Dir, rd))
	}
	if err := worker.PackageJar(outJar, classesDir, absResDirs, m.Main); err != nil {
		return &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(mStart).Milliseconds()}
	}

	abiHash, err := abi.HashJarABI(outJar)
	if err != nil {
		abiHash = key // fallback
	}
	_ = store.PutJar(key, m.ID, outJar, abiHash, components)

	return &ModuleResult{
		ID:         m.ID,
		Status:     "built",
		CacheKey:   key,
		ABISHA256:  abiHash,
		JarPath:    outJar,
		DurationMs: time.Since(mStart).Milliseconds(),
	}
}

// ComputeClasspath gathers all JARs and ABI/Maven hashes for a module (or its tests).
func ComputeClasspath(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	forTest bool,
) (jars []string, abiInputs string, mavenHashes map[string]string) {
	seenJars := make(map[string]bool)
	mavenHashes = make(map[string]string)
	var abiParts []string

	addMavenRoot := func(coord string) {
		for _, ga := range closures[coord] {
			if m.Exclude[ga] {
				continue
			}
			if art, ok := artifacts[ga]; ok && art.Path != "" {
				if !seenJars[art.Path] {
					seenJars[art.Path] = true
					jars = append(jars, art.Path)
				}
				mavenHashes[ga] = art.SHA256
			}
		}
	}

	// Always include kotlin-stdlib
	addMavenRoot("org.jetbrains.kotlin:kotlin-stdlib:" + proj.Kotlin)
	for _, c := range m.MavenDeps {
		addMavenRoot(c)
	}
	if !forTest {
		for _, c := range m.CompileOnlyMaven {
			addMavenRoot(c)
		}
	} else {
		for _, c := range m.RuntimeOnlyMaven {
			addMavenRoot(c)
		}
		for _, c := range m.TestMavenDeps {
			addMavenRoot(c)
		}
	}

	// Collect transitive project dependencies (all API deps + direct deps; for runtime/test include all transitive)
	projQueue := append([]string{}, m.ProjectDeps...)
	if forTest {
		projQueue = append([]string{m.ID}, projQueue...)
		projQueue = append(projQueue, m.TestProjectDeps...)
	}
	seenProj := make(map[string]bool)
	for len(projQueue) > 0 {
		pid := projQueue[0]
		projQueue = projQueue[1:]
		if seenProj[pid] {
			continue
		}
		seenProj[pid] = true

		mu.Lock()
		res := results[pid]
		mu.Unlock()
		if res != nil && res.JarPath != "" {
			if !seenJars[res.JarPath] {
				seenJars[res.JarPath] = true
				jars = append(jars, res.JarPath)
			}
			abiParts = append(abiParts, pid+"="+res.ABISHA256)
		}

		if pm, ok := proj.Modules[pid]; ok {
			if forTest {
				projQueue = append(projQueue, pm.ProjectDeps...)
				for _, c := range pm.MavenDeps {
					addMavenRoot(c)
				}
			} else {
				projQueue = append(projQueue, pm.ProjectAPIDeps...)
				for _, c := range pm.MavenAPIDeps {
					addMavenRoot(c)
				}
			}
		}
	}

	sort.Strings(abiParts)
	return jars, strings.Join(abiParts, ";"), mavenHashes
}

func mavenHashesString(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(m[k])
		sb.WriteByte(';')
	}
	return sb.String()
}

func pluginArtifactCoord(name, kotlinVer string) (string, bool) {
	switch strings.ToLower(name) {
	case "spring", "allopen", "kotlin-spring", "kotlin-allopen":
		return "org.jetbrains.kotlin:kotlin-allopen:" + kotlinVer, true
	case "noarg", "jpa", "kotlin-noarg":
		return "org.jetbrains.kotlin:kotlin-noarg:" + kotlinVer, true
	case "serialization", "kotlinx-serialization":
		return "org.jetbrains.kotlin:kotlin-serialization:" + kotlinVer, true
	default:
		if strings.Contains(name, ":") {
			return name, true
		}
		return "", false
	}
}

func safeName(id string) string {
	return strings.ReplaceAll(id, ":", "__")
}

// resolveSubgraph returns the topologically sorted list of modules needed for targets.
func resolveSubgraph(proj *config.Project, targets []string) ([]string, error) {
	if len(targets) == 0 {
		targets = proj.ModuleOrder
	}
	needed := make(map[string]bool)
	var visit func(id string, stack map[string]bool) error
	visit = func(id string, stack map[string]bool) error {
		id = strings.TrimPrefix(id, ":")
		if _, ok := proj.Modules[id]; !ok {
			return fmt.Errorf("unknown module %q", id)
		}
		if stack[id] {
			return fmt.Errorf("dependency cycle involving module %q", id)
		}
		if needed[id] {
			return nil
		}
		stack[id] = true
		for _, dep := range proj.Modules[id].ProjectDeps {
			if err := visit(dep, stack); err != nil {
				return err
			}
		}
		delete(stack, id)
		needed[id] = true
		return nil
	}

	stack := make(map[string]bool)
	for _, t := range targets {
		if err := visit(t, stack); err != nil {
			return nil, err
		}
	}

	var order []string
	for _, id := range proj.ModuleOrder {
		if needed[id] {
			order = append(order, id)
		}
	}
	return order, nil
}

// AffectedModules returns modules that contain changed files or depend on changed modules.
func AffectedModules(proj *config.Project, changedFiles []string) []string {
	directlyAffected := make(map[string]bool)
	for _, f := range changedFiles {
		absF, err := filepath.Abs(filepath.Join(proj.RootDir, f))
		if err != nil {
			absF = f
		}
		for _, id := range proj.ModuleOrder {
			m := proj.Modules[id]
			rel, err := filepath.Rel(m.Dir, absF)
			if err == nil && !strings.HasPrefix(rel, "..") {
				directlyAffected[id] = true
			}
		}
	}

	// Reverse dependency graph
	revDeps := make(map[string][]string)
	for _, id := range proj.ModuleOrder {
		for _, dep := range proj.Modules[id].ProjectDeps {
			revDeps[dep] = append(revDeps[dep], id)
		}
	}

	affected := make(map[string]bool)
	var queue []string
	for id := range directlyAffected {
		affected[id] = true
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range revDeps[cur] {
			if !affected[nxt] {
				affected[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}

	var out []string
	for _, id := range proj.ModuleOrder {
		if affected[id] {
			out = append(out, id)
		}
	}
	return out
}
