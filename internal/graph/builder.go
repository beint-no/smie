package graph

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/beint-no/smie/internal/generators"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

type BuildOptions struct {
	Targets        []string
	Jobs           int
	RefreshLock    bool
	NoCache        bool
	IncludeTest    bool
	PackageBoot    bool
	PackageDist    bool
	WriteDevLaunch bool
}

type ModuleResult struct {
	ID              string              `json:"id"`
	Status          string              `json:"status"` // "cached", "built", "empty", "failed", "skipped"
	DurationMs      int64               `json:"duration_ms"`
	CacheKey        string              `json:"cache_key,omitempty"`
	ABISHA256       string              `json:"abi_sha256,omitempty"`
	JarPath         string              `json:"jar_path,omitempty"`
	CachedJarPath   string              `json:"-"` // immutable content-addressed path for SmieWorker classpath!
	BootJarPath     string              `json:"boot_jar_path,omitempty"`
	DistDir         string              `json:"dist_dir,omitempty"`
	DevLaunchDir    string              `json:"dev_launch_dir,omitempty"`
	VevManifestPath string              `json:"vev_manifest_path,omitempty"`
	Diagnostics     []worker.Diagnostic `json:"diagnostics,omitempty"`
	Error           string              `json:"error,omitempty"`
}

type BuildResult struct {
	OK          bool                               `json:"ok"`
	DurationMs  int64                              `json:"duration_ms"`
	ResolveMs   int64                              `json:"resolve_ms"`
	Built       int                                `json:"built"`
	Cached      int                                `json:"cached"`
	Failed      int                                `json:"failed"`
	Modules     map[string]*ModuleResult           `json:"modules"`
	ModuleOrder []string                           `json:"module_order"`
	Artifacts   map[string]*maven.ResolvedArtifact `json:"-"`
	Closures    map[string][]string                `json:"-"`
}

// LastBuildTrace is stored in .smie/last-build.json to power `smie explain <module>`.
type LastBuildTrace struct {
	Timestamp time.Time                     `json:"timestamp"`
	Modules   map[string]LastBuildModRecord `json:"modules"`
}

type LastBuildModRecord struct {
	Status       string `json:"status"`
	CacheKey     string `json:"cache_key"`
	PrevCacheKey string `json:"prev_cache_key,omitempty"`
	ABISHA256    string `json:"abi_sha256"`
	DurationMs   int64  `json:"duration_ms"`
}

// CollectWorkspaceMavenRoots collects the complete workspace-wide set of Maven roots
// (main + test + tools + plugins + Pgway) so smie.lock stays 100% invariant regardless
// of whether the user builds a single module, runs tests, or builds the entire workspace.
func CollectWorkspaceMavenRoots(proj *config.Project) ([]string, map[string]string) {
	rootSet := make(map[string]bool)
	stdlibCoord := "org.jetbrains.kotlin:kotlin-stdlib:" + proj.Kotlin
	rootSet[stdlibCoord] = true

	pluginCoords := map[string]string{}
	needKSP := false
	needVev := false
	needBootLoader := false
	needPgway := false

	for _, id := range proj.ModuleOrder {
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
		for _, c := range m.AnnotationProcessors {
			rootSet[c] = true
		}
		for _, c := range m.TestMavenDeps {
			rootSet[c] = true
		}
		for _, c := range m.TestRuntimeOnlyMaven {
			rootSet[c] = true
		}
		for _, p := range m.Plugins {
			if coord, ok := PluginArtifactCoord(p, proj.Kotlin); ok {
				pluginCoords[p] = coord
				rootSet[coord] = true
			}
		}
		if m.Vev != nil && (m.Vev.Enabled || m.Vev.VerifyTableUsage) && proj.Vev != "" {
			needVev = true
		}
		if m.Thim != nil && m.Thim.Enabled && proj.Thim != "" {
			needKSP = true
			rootSet["no.beint.thim:compiler:"+proj.Thim] = true
		}
		if m.Riss != nil && m.Riss.Enabled && proj.Riss != "" {
			needKSP = true
			rootSet["no.beint.riss:compiler:"+proj.Riss] = true
		}
		if m.Pgway != nil && m.Pgway.Enabled && proj.Pgway != "" {
			needPgway = true
		}
		if m.KSP != nil && len(m.KSP.Processors) > 0 {
			needKSP = true
			for _, p := range m.KSP.Processors {
				if resolved, ok := proj.Dependencies[p]; ok {
					rootSet[resolved] = true
				} else {
					rootSet[p] = true
				}
			}
		}
		for _, g := range m.Generators {
			for _, d := range g.ClasspathDeps {
				if resolved, ok := proj.Dependencies[d]; ok {
					rootSet[resolved] = true
				} else {
					rootSet[d] = true
				}
			}
		}
		if m.Type == "spring-boot" && proj.SpringBoot != "" {
			needBootLoader = true
		}
	}

	if needVev {
		rootSet["no.beint.vev:compiler:"+proj.Vev] = true
	}
	if needKSP {
		rootSet["com.google.devtools.ksp:symbol-processing-aa-embeddable:"+proj.KSP] = true
		rootSet["com.google.devtools.ksp:symbol-processing-common-deps:"+proj.KSP] = true
		rootSet["com.google.devtools.ksp:symbol-processing-api:"+proj.KSP] = true
		rootSet["org.jetbrains.kotlinx:kotlinx-coroutines-core-jvm:1.11.0"] = true
	}
	if needBootLoader {
		rootSet["org.springframework.boot:spring-boot-loader-tools:"+proj.SpringBoot] = true
	}
	if needPgway {
		rootSet["no.beint.pgway:core:"+proj.Pgway] = true
		rootSet["org.postgresql:postgresql:42.7.15"] = true
	}

	roots := make([]string, 0, len(rootSet))
	for r := range rootSet {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	return roots, pluginCoords
}

// Build compiles the requested target modules (and their transitive dependencies) in parallel
// using a critical-path max-heap priority queue scheduler.
func Build(proj *config.Project, opts BuildOptions) (*BuildResult, error) {
	start := time.Now()
	if opts.Jobs <= 0 {
		opts.Jobs = 8
	}

	targetOrder, err := resolveSubgraph(proj, opts.Targets, opts.IncludeTest)
	if err != nil {
		return nil, err
	}

	resStart := time.Now()
	roots, pluginCoords := CollectWorkspaceMavenRoots(proj)

	artifacts, closures, err := maven.ResolveWithLockfile(proj.RootDir, roots, proj.BOMs, proj.Repositories, opts.RefreshLock)
	if err != nil {
		return nil, fmt.Errorf("dependency resolution: %w", err)
	}
	if err := ApplyLocalOverrides(proj, artifacts, closures, opts); err != nil {
		return nil, err
	}
	resolveMs := time.Since(resStart).Milliseconds()

	store := cache.NewStore()
	sc := cache.LoadStatCache(proj.RootDir)
	defer sc.Save()

	pool := worker.NewPool(proj.Kotlin, proj.Repositories, opts.Jobs)
	defer pool.Close()

	// Build DAG dependencies within targetOrder (ProjectDeps + RuntimeProjectDeps + generator.DependsOnModules)
	inDegree := make(map[string]int, len(targetOrder))
	dependents := make(map[string][]string, len(targetOrder))
	inSubgraph := make(map[string]bool, len(targetOrder))
	for _, id := range targetOrder {
		inSubgraph[id] = true
	}
	for _, id := range targetOrder {
		m := proj.Modules[id]
		seen := make(map[string]bool)
		addEdge := func(dep string) {
			dep = strings.TrimPrefix(dep, ":")
			if inSubgraph[dep] && !seen[dep] && dep != id {
				seen[dep] = true
				inDegree[id]++
				dependents[dep] = append(dependents[dep], id)
			}
		}
		for _, dep := range m.ProjectDeps {
			addEdge(dep)
		}
		for _, dep := range m.RuntimeProjectDeps {
			addEdge(dep)
		}
		for _, g := range m.Generators {
			for _, dep := range g.DependsOnModules {
				addEdge(dep)
			}
		}
	}

	// Compute critical-path priority weights (bottleneck modules with heavy dependents or KSP/Vev start FIRST)
	critWeight := computeCriticalPathWeights(proj, targetOrder, dependents)

	results := make(map[string]*ModuleResult, len(targetOrder))
	var mu sync.Mutex
	var failedAny bool

	pq := &priorityQueue{}
	heap.Init(pq)
	for _, id := range targetOrder {
		if inDegree[id] == 0 {
			heap.Push(pq, pqItem{id: id, priority: critWeight[id]})
		}
	}

	cond := sync.NewCond(&mu)
	remaining := len(targetOrder)

	var wg sync.WaitGroup
	for i := 0; i < opts.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for pq.Len() == 0 && remaining > 0 {
					cond.Wait()
				}
				if pq.Len() == 0 && remaining == 0 {
					mu.Unlock()
					return
				}
				item := heap.Pop(pq).(pqItem)
				abort := failedAny
				mu.Unlock()

				var res *ModuleResult
				if abort {
					res = &ModuleResult{ID: item.id, Status: "skipped"}
				} else {
					res = buildSingleModule(proj, proj.Modules[item.id], results, &mu, artifacts, closures, pluginCoords, store, sc, pool, opts)
				}

				mu.Lock()
				results[item.id] = res
				if res.Status == "failed" {
					failedAny = true
				}
				remaining--
				for _, nextID := range dependents[item.id] {
					inDegree[nextID]--
					if inDegree[nextID] == 0 {
						heap.Push(pq, pqItem{id: nextID, priority: critWeight[nextID]})
					}
				}
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// Package Spring Boot BootJar(s), layered dist, or dev-launch if requested
	if !failedAny && (opts.PackageBoot || opts.PackageDist || opts.WriteDevLaunch) {
		for _, id := range targetOrder {
			m := proj.Modules[id]
			isApp := m.Type == "spring-boot" || m.Type == "app"
			if !isApp {
				continue
			}
			if opts.PackageBoot && m.Type == "spring-boot" {
				bootJar, err := packageSpringBootApp(proj, m, results, &mu, artifacts, closures, store, pool, opts.NoCache)
				if err != nil {
					results[id].Status = "failed"
					results[id].Error = err.Error()
					failedAny = true
				} else {
					results[id].BootJarPath = bootJar
				}
			}
			if opts.PackageDist {
				distDir, err := packageLayeredDistApp(proj, m, results, &mu, artifacts, closures, store, pool, opts.NoCache)
				if err != nil {
					results[id].Status = "failed"
					results[id].Error = err.Error()
					failedAny = true
				} else {
					results[id].DistDir = distDir
				}
			}
			if opts.WriteDevLaunch && !opts.PackageBoot && !opts.PackageDist {
				dlDir, err := prepareDevLaunch(proj, m, results, &mu, artifacts, closures, store, pool, opts.NoCache)
				if err != nil {
					results[id].Status = "failed"
					results[id].Error = err.Error()
					failedAny = true
				} else {
					results[id].DevLaunchDir = dlDir
				}
			}
		}
	}

	saveLastBuildTrace(proj.RootDir, results)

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

type pqItem struct {
	id       string
	priority int
}

type priorityQueue []pqItem

func (p priorityQueue) Len() int           { return len(p) }
func (p priorityQueue) Less(i, j int) bool { return p[i].priority > p[j].priority } // max-heap
func (p priorityQueue) Swap(i, j int)      { p[i], p[j] = p[j], p[i] }
func (p *priorityQueue) Push(x any)        { *p = append(*p, x.(pqItem)) }
func (p *priorityQueue) Pop() any {
	old := *p
	n := len(old)
	item := old[n-1]
	*p = old[:n-1]
	return item
}

func computeCriticalPathWeights(proj *config.Project, order []string, dependents map[string][]string) map[string]int {
	memo := make(map[string]int, len(order))
	var dfs func(id string) int
	dfs = func(id string) int {
		if v, ok := memo[id]; ok {
			return v
		}
		m := proj.Modules[id]
		cost := 10
		if m != nil {
			if (m.Thim != nil && m.Thim.Enabled) || (m.Riss != nil && m.Riss.Enabled) || (m.KSP != nil && len(m.KSP.Processors) > 0) {
				cost += 120
			}
			if m.Vev != nil && m.Vev.Enabled {
				cost += 30
			}
			if m.Type == "spring-boot" {
				cost += 40
			}
		}
		maxChild := 0
		fanout := len(dependents[id])
		for _, child := range dependents[id] {
			if cw := dfs(child); cw > maxChild {
				maxChild = cw
			}
		}
		total := cost + maxChild + fanout*5
		memo[id] = total
		return total
	}
	for _, id := range order {
		dfs(id)
	}
	return memo
}

func saveLastBuildTrace(rootDir string, results map[string]*ModuleResult) {
	tracePath := filepath.Join(rootDir, ".smie", "last-build.json")
	prev := LastBuildTrace{Modules: map[string]LastBuildModRecord{}}
	if b, err := os.ReadFile(tracePath); err == nil {
		_ = json.Unmarshal(b, &prev)
		if prev.Modules == nil {
			prev.Modules = map[string]LastBuildModRecord{}
		}
	}
	next := LastBuildTrace{
		Timestamp: time.Now().UTC(),
		Modules:   make(map[string]LastBuildModRecord, len(prev.Modules)+len(results)),
	}
	for id, rec := range prev.Modules {
		next.Modules[id] = rec
	}
	for id, mr := range results {
		if mr == nil || mr.CacheKey == "" {
			continue
		}
		prevKey := prev.Modules[id].CacheKey
		if prevKey == mr.CacheKey {
			prevKey = prev.Modules[id].PrevCacheKey
		}
		next.Modules[id] = LastBuildModRecord{
			Status:       mr.Status,
			CacheKey:     mr.CacheKey,
			PrevCacheKey: prevKey,
			ABISHA256:    mr.ABISHA256,
			DurationMs:   mr.DurationMs,
		}
	}
	_ = os.MkdirAll(filepath.Dir(tracePath), 0o755)
	if data, err := json.MarshalIndent(next, "", "  "); err == nil {
		tmp := fmt.Sprintf("%s.tmp.%d", tracePath, time.Now().UnixNano())
		if os.WriteFile(tmp, data, 0o644) == nil {
			_ = os.Rename(tmp, tracePath)
		}
	}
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
	sc *cache.StatCache,
	pool *worker.Pool,
	opts BuildOptions,
) *ModuleResult {
	mStart := time.Now()
	failMod := func(errMsg string, diags []worker.Diagnostic) *ModuleResult {
		return &ModuleResult{
			ID:          m.ID,
			Status:      "failed",
			Error:       errMsg,
			Diagnostics: diags,
			DurationMs:  time.Since(mStart).Milliseconds(),
		}
	}

	// Step A: Vev SQL codegen
	vevKtDir, vevManifest, err := RunModuleVev(proj, m, artifacts, closures, store, sc, pool, opts.NoCache)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	// Step B: Module [[generators]] (quiz-data, graphql, java-exec, exec)
	genKtDirs, genJavaDirs, genResDirs, err := generators.RunAll(proj, m, artifacts, closures, store, sc, pool, opts.NoCache)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	// Compute compile classpath (Maven + upstream project JARs + upstream ABI hashes)
	cpJars, projectDepJars, abiInputs, mavenHashes := ComputeClasspath(proj, m, results, mu, artifacts, closures, "compile")

	// Collect source roots for KSP2 + Kotlin/Java compilation
	var ktSrcDirs, javaSrcDirs []string
	for _, sd := range m.SrcDirs {
		abs := filepath.Join(m.Dir, sd)
		if strings.Contains(sd, "kotlin") {
			ktSrcDirs = append(ktSrcDirs, abs)
		} else {
			javaSrcDirs = append(javaSrcDirs, abs)
		}
	}
	if vevKtDir != "" {
		ktSrcDirs = append(ktSrcDirs, vevKtDir)
	}
	ktSrcDirs = append(ktSrcDirs, genKtDirs...)
	javaSrcDirs = append(javaSrcDirs, genJavaDirs...)

	// Step C: KSP2 (Thim + Riss + generic [ksp])
	kspOut, kspDiags, err := RunModuleKSP(
		proj, m, ktSrcDirs, javaSrcDirs, cpJars, projectDepJars,
		abiInputs, mavenHashes, artifacts, closures, store, sc, pool, opts.NoCache,
	)
	if err != nil {
		return failMod(err.Error(), kspDiags)
	}

	var extraResDirs []string
	extraResDirs = append(extraResDirs, genResDirs...)
	if kspOut != nil {
		if kspOut.KotlinDir != "" {
			ktSrcDirs = append(ktSrcDirs, kspOut.KotlinDir)
		}
		if kspOut.JavaDir != "" {
			javaSrcDirs = append(javaSrcDirs, kspOut.JavaDir)
		}
		if kspOut.ResourceDir != "" {
			extraResDirs = append(extraResDirs, kspOut.ResourceDir)
		}
	}

	// Collect all source and resource files
	var ktFiles, javaFiles []string
	for _, d := range ktSrcDirs {
		files, _ := cache.CollectFiles(d, []string{"."}, []string{".kt"})
		ktFiles = append(ktFiles, files...)
	}
	for _, d := range javaSrcDirs {
		files, _ := cache.CollectFiles(d, []string{"."}, []string{".java"})
		javaFiles = append(javaFiles, files...)
	}
	for _, sd := range m.SrcDirs {
		abs := filepath.Join(m.Dir, sd)
		if strings.Contains(sd, "kotlin") {
			jfs, _ := cache.CollectFiles(abs, []string{"."}, []string{".java"})
			javaFiles = append(javaFiles, jfs...)
		} else {
			kfs, _ := cache.CollectFiles(abs, []string{"."}, []string{".kt"})
			ktFiles = append(ktFiles, kfs...)
		}
	}
	ktFiles = uniqueSorted(ktFiles)
	javaFiles = uniqueSorted(javaFiles)

	resFiles, err := cache.CollectFiles(m.Dir, m.ResourceDirs, nil)
	if err != nil {
		return failMod(err.Error(), nil)
	}
	for _, rd := range extraResDirs {
		ef, _ := cache.CollectFiles(rd, []string{"."}, nil)
		resFiles = append(resFiles, ef...)
	}
	resFiles = uniqueSorted(resFiles)

	if len(ktFiles) == 0 && len(javaFiles) == 0 && len(resFiles) == 0 {
		return &ModuleResult{
			ID:              m.ID,
			Status:          "empty",
			VevManifestPath: vevManifest,
			DurationMs:      time.Since(mStart).Milliseconds(),
		}
	}

	// Build Kotlin plugin args (-Xplugin + -P presets)
	ktArgs := append([]string{}, m.KotlinArgs...)
	for _, p := range m.Plugins {
		if coord, ok := pluginCoords[p]; ok {
			if c, err := maven.ParseCoord(coord); err == nil {
				if art, ok := artifacts[c.GA()]; ok && art.Path != "" {
					ktArgs = append(ktArgs, "-Xplugin="+art.Path)
					mavenHashes[coord] = art.SHA256
					if strings.EqualFold(p, "spring") || strings.EqualFold(p, "kotlin-spring") {
						ktArgs = append(ktArgs, "-P", "plugin:org.jetbrains.kotlin.allopen:preset=spring")
					}
				}
			}
		}
	}

	// Collect javac annotation processors classpath
	var procCp []string
	var procHashParts []string
	seenProc := make(map[string]bool)
	for _, ap := range m.AnnotationProcessors {
		for _, ga := range closures[ap] {
			if art, ok := artifacts[ga]; ok && art.Path != "" && !seenProc[art.Path] {
				seenProc[art.Path] = true
				procCp = append(procCp, art.Path)
				procHashParts = append(procHashParts, ga+"="+art.SHA256)
			}
		}
	}
	sort.Strings(procCp)
	sort.Strings(procHashParts)

	// Resource exclusions (include Thim template/i18n exclusions automatically!)
	resExcludes := append([]string{}, m.ResourceExcludes...)
	if m.Thim != nil && m.Thim.Enabled {
		resExcludes = append(resExcludes, "i18n/")
		if config.BoolVal(m.Thim.StrictTemplates, true) {
			resExcludes = append(resExcludes, "templates/")
		}
	}

	outJar := filepath.Join(proj.RootDir, ".smie", "out", safeName(m.ID)+".jar")

	components := map[string]string{
		"v":            "2",
		"module":       m.ID,
		"kotlin":       proj.Kotlin,
		"jvm":          config.JVMTarget,
		"main":         m.Main,
		"kotlin_args":  strings.Join(ktArgs, "|"),
		"javac_args":   strings.Join(m.JavacArgs, "|"),
		"plugins":      strings.Join(m.Plugins, "|"),
		"ap_cp":        strings.Join(procHashParts, ";"),
		"res_excludes": strings.Join(resExcludes, "|"),
		"abi_inputs":   abiInputs,
		"maven_deps":   mavenHashesString(mavenHashes),
	}

	allFiles := make([]string, 0, len(ktFiles)+len(javaFiles)+len(resFiles))
	allFiles = append(allFiles, ktFiles...)
	allFiles = append(allFiles, javaFiles...)
	allFiles = append(allFiles, resFiles...)

	key, err := sc.ComputeKeyFast(components, proj.RootDir, allFiles)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	if !opts.NoCache {
		if abiHash, hit := store.GetJar(key, outJar); hit {
			return &ModuleResult{
				ID:              m.ID,
				Status:          "cached",
				CacheKey:        key,
				ABISHA256:       abiHash,
				JarPath:         outJar,
				CachedJarPath:   store.JarPath(key),
				VevManifestPath: vevManifest,
				DurationMs:      time.Since(mStart).Milliseconds(),
			}
		}
	}

	classesDir := filepath.Join(proj.RootDir, ".smie", "classes", safeName(m.ID))
	_ = os.RemoveAll(classesDir)
	if err := os.MkdirAll(classesDir, 0o755); err != nil {
		return failMod(err.Error(), nil)
	}

	if len(ktFiles) > 0 || len(javaFiles) > 0 {
		resp, err := pool.Compile(worker.CompileRequest{
			KtFiles:            ktFiles,
			JavaFiles:          javaFiles,
			Classpath:          cpJars,
			ProcessorClasspath: procCp,
			KotlinArgs:         ktArgs,
			JavacArgs:          m.JavacArgs,
			OutDir:             classesDir,
			ModuleName:         safeName(m.ID),
		})
		if err != nil {
			return failMod(err.Error(), nil)
		}
		if !resp.OK {
			errMsg := resp.Error
			if errMsg == "" {
				errMsg = "compilation failed"
			}
			return failMod(errMsg, resp.Diagnostics)
		}
	}

	var absResDirs []string
	for _, rd := range m.ResourceDirs {
		absResDirs = append(absResDirs, filepath.Join(m.Dir, rd))
	}
	if err := worker.PackageJar(outJar, classesDir, absResDirs, resExcludes, extraResDirs, m.Main); err != nil {
		return failMod(err.Error(), nil)
	}

	abiHash, err := abi.HashJarABI(outJar)
	if err != nil {
		abiHash = key
	}
	cachedJar := outJar
	if err := store.PutJar(key, m.ID, outJar, abiHash, components); err == nil {
		cachedJar = store.JarPath(key)
	}

	return &ModuleResult{
		ID:              m.ID,
		Status:          "built",
		CacheKey:        key,
		ABISHA256:       abiHash,
		JarPath:         outJar,
		CachedJarPath:   cachedJar,
		VevManifestPath: vevManifest,
		DurationMs:      time.Since(mStart).Milliseconds(),
	}
}

func ensureSpringIndex(
	proj *config.Project,
	m *config.Module,
	appRes *ModuleResult,
	projJars []string,
	runtimeKeys string,
	store *cache.Store,
	pool *worker.Pool,
	noCache bool,
) (string, string, error) {
	if m.Type != "spring-boot" || (m.SpringBoot != nil && !config.BoolVal(m.SpringBoot.SpringComponentsIndex, true)) {
		return "", "", nil
	}
	springIdxPath := filepath.Join(proj.RootDir, ".smie", "spring-index", safeName(m.ID), "META-INF", "spring.components")
	h := sha256.New()
	h.Write([]byte("spring-index:v1\n"))
	h.Write([]byte("app=" + appRes.CacheKey + "\n"))
	h.Write([]byte("deps=" + runtimeKeys + "\n"))
	idxKey := hex.EncodeToString(h.Sum(nil))

	if !noCache && store.GetBlob(idxKey, "spring.components", springIdxPath) {
		return springIdxPath, idxKey, nil
	}
	allProjectJars := append([]string{appRes.JarPath}, projJars...)
	resp, err := pool.GenerateSpringIndex(allProjectJars, springIdxPath)
	if err != nil {
		return "", "", fmt.Errorf("generate spring.components: %w", err)
	}
	if !resp.OK {
		return "", "", fmt.Errorf("generate spring.components: %s", formatRespError(resp))
	}
	_ = store.PutBlob(idxKey, "spring.components", springIdxPath)
	return springIdxPath, idxKey, nil
}

func packageSpringBootApp(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	store *cache.Store,
	pool *worker.Pool,
	noCache bool,
) (string, error) {
	appRes := results[m.ID]
	if appRes == nil || appRes.JarPath == "" {
		return "", fmt.Errorf("spring-boot app %s has no compiled JAR", m.ID)
	}
	if m.Main == "" {
		return "", fmt.Errorf("spring-boot app %s has no main class configured", m.ID)
	}

	loaderToolsJar := ""
	if art, ok := artifacts["org.springframework.boot:spring-boot-loader-tools"]; ok {
		loaderToolsJar = art.Path
	}
	if loaderToolsJar == "" {
		return "", fmt.Errorf("spring-boot-loader-tools:%s not resolved", proj.SpringBoot)
	}

	runtimeJars, projJars, runtimeKeys, _ := ComputeClasspath(proj, m, results, mu, artifacts, closures, "runtime")

	springIdxPath, _, err := ensureSpringIndex(proj, m, appRes, projJars, runtimeKeys, store, pool, noCache)
	if err != nil {
		return "", err
	}

	bootJarPath := filepath.Join(proj.RootDir, ".smie", "out", safeName(m.ID)+"-boot.jar")
	if err := worker.PackageBootJar(
		bootJarPath,
		m.ID,
		proj.Version,
		proj.SpringBoot,
		m.Main,
		loaderToolsJar,
		springIdxPath,
		appRes.JarPath,
		runtimeJars,
	); err != nil {
		return "", err
	}

	writeDevLaunch(proj, m, appRes.JarPath, springIdxPath, runtimeJars)
	return bootJarPath, nil
}

func packageLayeredDistApp(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	store *cache.Store,
	pool *worker.Pool,
	noCache bool,
) (string, error) {
	appRes := results[m.ID]
	if appRes == nil || appRes.JarPath == "" {
		return "", fmt.Errorf("app %s has no compiled JAR", m.ID)
	}
	if m.Main == "" {
		return "", fmt.Errorf("app %s has no main class configured", m.ID)
	}

	runtimeJars, projJars, runtimeKeys, mavenHashes := ComputeClasspath(proj, m, results, mu, artifacts, closures, "runtime")
	projSet := make(map[string]bool, len(projJars)+1)
	projSet[appRes.JarPath] = true
	for _, pj := range projJars {
		projSet[pj] = true
	}
	var externalJars []string
	for _, rj := range runtimeJars {
		if !projSet[rj] {
			externalJars = append(externalJars, rj)
		}
	}

	springIdxPath, springIdxKey, err := ensureSpringIndex(proj, m, appRes, projJars, runtimeKeys, store, pool, noCache)
	if err != nil {
		return "", err
	}

	distKey := ""
	if !noCache {
		dh := sha256.New()
		dh.Write([]byte("dist:v1\n"))
		dh.Write([]byte("app=" + appRes.CacheKey + "\n"))
		dh.Write([]byte("main=" + m.Main + "\n"))
		dh.Write([]byte("ver=" + proj.Version + "\n"))
		dh.Write([]byte("sidx=" + springIdxKey + "\n"))
		dh.Write([]byte("proj=" + runtimeKeys + "\n"))
		dh.Write([]byte("mvn=" + mavenHashesString(mavenHashes) + "\n"))
		distKey = hex.EncodeToString(dh.Sum(nil))
	}

	distDir := filepath.Join(proj.RootDir, ".smie", "dist", safeName(m.ID))
	if err := worker.PackageLayeredDist(
		distDir,
		distKey,
		m.ID,
		proj.Version,
		m.Main,
		springIdxPath,
		appRes.JarPath,
		projJars,
		externalJars,
		cache.CowCopy,
	); err != nil {
		return "", err
	}

	writeDevLaunch(proj, m, appRes.JarPath, springIdxPath, runtimeJars)
	return distDir, nil
}

func prepareDevLaunch(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	store *cache.Store,
	pool *worker.Pool,
	noCache bool,
) (string, error) {
	appRes := results[m.ID]
	if appRes == nil || appRes.JarPath == "" {
		return "", fmt.Errorf("app %s has no compiled JAR", m.ID)
	}
	if m.Main == "" {
		return "", fmt.Errorf("app %s has no main class configured", m.ID)
	}
	runtimeJars, projJars, runtimeKeys, _ := ComputeClasspath(proj, m, results, mu, artifacts, closures, "runtime")
	springIdxPath, _, err := ensureSpringIndex(proj, m, appRes, projJars, runtimeKeys, store, pool, noCache)
	if err != nil {
		return "", err
	}
	return writeDevLaunch(proj, m, appRes.JarPath, springIdxPath, runtimeJars), nil
}

func writeDevLaunch(proj *config.Project, m *config.Module, appJar, springIdxPath string, runtimeJars []string) string {
	dir := filepath.Join(proj.RootDir, ".smie", "dev-launch", safeName(m.ID))
	_ = os.MkdirAll(dir, 0o755)
	var cp []string
	if springIdxPath != "" {
		cp = append(cp, filepath.Dir(filepath.Dir(springIdxPath)))
	}
	for _, rd := range m.ResourceDirs {
		abs := filepath.Join(m.Dir, rd)
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			cp = append(cp, abs)
		}
	}
	cp = append(cp, appJar)
	for _, j := range runtimeJars {
		if j != appJar {
			cp = append(cp, j)
		}
	}

	jvmArgs := []string{"--enable-preview", "--enable-native-access=ALL-UNNAMED", "--illegal-native-access=deny"}
	env := map[string]string{"SPRING_PROFILES_ACTIVE": "dev"}
	if m.SpringBoot != nil {
		if len(m.SpringBoot.DevLaunchJVMArgs) > 0 {
			jvmArgs = append(jvmArgs, m.SpringBoot.DevLaunchJVMArgs...)
		}
		for k, v := range m.SpringBoot.DevLaunchEnv {
			env[k] = v
		}
	}
	args := append(jvmArgs, "-cp", strings.Join(cp, string(os.PathListSeparator)), m.Main)
	var lines []string
	for _, a := range args {
		lines = append(lines, fmt.Sprintf("%q", a))
	}
	_ = os.WriteFile(filepath.Join(dir, "java.args"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)

	launchMeta := map[string]any{
		"java":        worker.FindJavaTool("java"),
		"environment": env,
		"directory":   proj.RootDir,
	}
	if b, err := json.MarshalIndent(launchMeta, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "launch.json"), b, 0o644)
	}
	return dir
}

// ComputeClasspath gathers all JARs, project dependency JARs, upstream fingerprint string, and Maven hashes.
// mode must be "compile", "runtime", or "test".
//   - "compile": returns ABI hashes for upstream project deps (impl-only edits do not invalidate downstream compilation).
//   - "runtime" / "test": returns FULL cache keys for all transitive runtime project deps (impl-only edits soundly invalidate tests & dist!).
func ComputeClasspath(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	mode string,
) (jars []string, projectDepJars []string, depKeys string, mavenHashes map[string]string) {
	seenJars := make(map[string]bool)
	mavenHashes = make(map[string]string)
	var keyParts []string
	isRuntime := mode == "runtime" || mode == "test"
	isTest := mode == "test"

	isExcluded := func(ga string) bool {
		grp := ga
		if idx := strings.IndexByte(ga, ':'); idx >= 0 {
			grp = ga[:idx]
		}
		if m.Exclude[ga] || m.Exclude[grp] || m.Exclude[grp+":*"] {
			return true
		}
		if isRuntime && (m.RuntimeExclude[ga] || m.RuntimeExclude[grp] || m.RuntimeExclude[grp+":*"]) {
			return true
		}
		return false
	}

	addMavenRoot := func(coord string) {
		for _, ga := range closures[coord] {
			if isExcluded(ga) {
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

	addMavenRoot("org.jetbrains.kotlin:kotlin-stdlib:" + proj.Kotlin)
	for _, c := range m.MavenDeps {
		addMavenRoot(c)
	}
	if mode == "compile" || isTest {
		for _, c := range m.CompileOnlyMaven {
			addMavenRoot(c)
		}
	}
	if isRuntime {
		for _, c := range m.RuntimeOnlyMaven {
			addMavenRoot(c)
		}
	}
	if isTest {
		for _, c := range m.TestMavenDeps {
			addMavenRoot(c)
		}
		for _, c := range m.TestRuntimeOnlyMaven {
			addMavenRoot(c)
		}
	}

	projQueue := append([]string{}, m.ProjectDeps...)
	if isRuntime {
		projQueue = append(projQueue, m.RuntimeProjectDeps...)
	}
	if isTest {
		projQueue = append([]string{m.ID}, projQueue...)
		projQueue = append(projQueue, m.TestProjectDeps...)
	}
	seenProj := make(map[string]bool)
	for len(projQueue) > 0 {
		pid := projQueue[0]
		projQueue = projQueue[1:]
		if seenProj[pid] || (!isTest && pid == m.ID) {
			continue
		}
		seenProj[pid] = true

		mu.Lock()
		res := results[pid]
		mu.Unlock()
		if res != nil && res.JarPath != "" {
			cpPath := res.JarPath
			if mode != "runtime" && res.CachedJarPath != "" {
				cpPath = res.CachedJarPath
			}
			if !seenJars[cpPath] {
				seenJars[cpPath] = true
				jars = append(jars, cpPath)
				if pid != m.ID {
					projectDepJars = append(projectDepJars, cpPath)
				}
			}
			if isRuntime {
				ck := res.CacheKey
				if ck == "" {
					ck = res.ABISHA256
				}
				keyParts = append(keyParts, pid+"="+ck)
			} else {
				keyParts = append(keyParts, pid+"="+res.ABISHA256)
			}
		}

		if pm, ok := proj.Modules[pid]; ok {
			if isRuntime {
				projQueue = append(projQueue, pm.ProjectDeps...)
				projQueue = append(projQueue, pm.RuntimeProjectDeps...)
				for _, c := range pm.MavenDeps {
					addMavenRoot(c)
				}
				for _, c := range pm.RuntimeOnlyMaven {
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

	sort.Strings(keyParts)
	sort.Strings(projectDepJars)
	return jars, projectDepJars, strings.Join(keyParts, ";"), mavenHashes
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

func PluginArtifactCoord(name, kotlinVer string) (string, bool) {
	switch strings.ToLower(name) {
	case "spring", "allopen", "kotlin-spring", "kotlin-allopen":
		return "org.jetbrains.kotlin:kotlin-allopen-compiler-plugin-embeddable:" + kotlinVer, true
	case "noarg", "jpa", "kotlin-noarg":
		return "org.jetbrains.kotlin:kotlin-noarg-compiler-plugin-embeddable:" + kotlinVer, true
	case "serialization", "kotlinx-serialization":
		return "org.jetbrains.kotlin:kotlin-serialization-compiler-plugin-embeddable:" + kotlinVer, true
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

func uniqueSorted(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	sort.Strings(items)
	out := items[:0]
	for i, s := range items {
		if i == 0 || s != items[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func resolveSubgraph(proj *config.Project, targets []string, includeTest bool) ([]string, error) {
	if len(targets) == 0 {
		targets = proj.ModuleOrder
	}
	needed := make(map[string]bool)
	var visit func(id string, stack map[string]bool) error
	visit = func(id string, stack map[string]bool) error {
		id = strings.TrimPrefix(id, ":")
		m, ok := proj.Modules[id]
		if !ok {
			return fmt.Errorf("unknown module %q", id)
		}
		if stack[id] {
			return fmt.Errorf("dependency cycle involving module %q", id)
		}
		if needed[id] {
			return nil
		}
		stack[id] = true
		for _, dep := range m.ProjectDeps {
			if err := visit(dep, stack); err != nil {
				return err
			}
		}
		for _, dep := range m.RuntimeProjectDeps {
			if err := visit(dep, stack); err != nil {
				return err
			}
		}
		for _, g := range m.Generators {
			for _, dep := range g.DependsOnModules {
				if err := visit(dep, stack); err != nil {
					return err
				}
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
		if includeTest {
			cleanT := strings.TrimPrefix(t, ":")
			if m, ok := proj.Modules[cleanT]; ok {
				for _, td := range m.TestProjectDeps {
					if err := visit(td, stack); err != nil {
						return nil, err
					}
				}
			}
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

	revDeps := make(map[string][]string)
	for _, id := range proj.ModuleOrder {
		for _, dep := range proj.Modules[id].ProjectDeps {
			revDeps[dep] = append(revDeps[dep], id)
		}
		for _, dep := range proj.Modules[id].RuntimeProjectDeps {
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
