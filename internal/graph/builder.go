package graph

import (
	"container/heap"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/beint-no/smie/internal/abi"
	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/generators"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

type BuildOptions struct {
	Scratch        bool // compile everything from scratch, as packaging does
	Targets        []string
	Jobs           int
	Lock           maven.LockMode
	NoCache        bool
	IncludeTest    bool
	PackageBoot    bool
	PackageDist    bool
	WriteDevLaunch bool
}

type ModuleResult struct {
	ID              string              `json:"id"`
	Status          string              `json:"status"`               // "cached", "built", "empty", "failed", "skipped"
	BlockedBy       string              `json:"blocked_by,omitempty"` // the failed module that caused a skip
	DurationMs      int64               `json:"duration_ms"`
	CacheKey        string              `json:"cache_key,omitempty"`
	ABISHA256       string              `json:"abi_sha256,omitempty"`
	JarPath         string              `json:"jar_path,omitempty"`
	CachedJarPath   string              `json:"-"` // immutable content-addressed path for SmieWorker classpath!
	BootJarPath     string              `json:"boot_jar_path,omitempty"`
	DistDir         string              `json:"dist_dir,omitempty"`
	DevLaunchDir    string              `json:"dev_launch_dir,omitempty"`
	Launch          *Launch             `json:"-"`
	VevManifestPath string              `json:"vev_manifest_path,omitempty"`
	Diagnostics     []worker.Diagnostic `json:"diagnostics,omitempty"`
	Error           string              `json:"error,omitempty"`
}

type BuildResult struct {
	OK          bool                     `json:"ok"`
	DurationMs  int64                    `json:"duration_ms"`
	ResolveMs   int64                    `json:"resolve_ms"`
	Built       int                      `json:"built"`
	Cached      int                      `json:"cached"`
	Failed      int                      `json:"failed"`
	Skipped     int                      `json:"skipped"`
	Modules     map[string]*ModuleResult `json:"modules"`
	ModuleOrder []string                 `json:"module_order"`
	Deps        *maven.Resolution        `json:"-"`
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
	deps, err := maven.ResolveWorkspace(proj.RootDir, WorkspaceRequest(proj), proj.Repositories, opts.Lock)
	if err != nil {
		return nil, fmt.Errorf("dependencies: %w", err)
	}
	if err := ApplyLocalOverrides(proj, deps, opts); err != nil {
		return nil, err
	}
	resolveMs := time.Since(resStart).Milliseconds()

	store := cache.NewStore()
	sc := cache.LoadStatCache(proj.RootDir)
	defer sc.Save()

	compilerCp, err := CompilerClasspath(proj, deps)
	if err != nil {
		return nil, err
	}
	pool := worker.NewPool(compilerCp, opts.Jobs)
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
		for _, dep := range m.ToolModules() {
			addEdge(dep)
		}
	}

	// Compute critical-path priority weights (bottleneck modules with heavy dependents or KSP/Vev start FIRST)
	critWeight := computeCriticalPathWeights(proj, targetOrder, dependents)

	results := make(map[string]*ModuleResult, len(targetOrder))
	var mu sync.Mutex
	var failedAny bool
	// Modules that do not depend on a failed one are still built, so one run reports everything that is wrong.
	blockedBy := map[string]string{}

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
		wg.Go(func() {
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
				blocked := blockedBy[item.id]
				mu.Unlock()

				var res *ModuleResult
				if blocked != "" {
					res = &ModuleResult{ID: item.id, Status: "skipped", BlockedBy: blocked}
				} else {
					res = buildSingleModule(proj, proj.Modules[item.id], results, &mu, deps, store, sc, pool, opts)
				}

				mu.Lock()
				results[item.id] = res
				if res.Status == "failed" {
					failedAny = true
					blocked = item.id
				}
				remaining--
				for _, nextID := range dependents[item.id] {
					if blocked != "" {
						blockedBy[nextID] = blocked
					}
					inDegree[nextID]--
					if inDegree[nextID] == 0 {
						heap.Push(pq, pqItem{id: nextID, priority: critWeight[nextID]})
					}
				}
				cond.Broadcast()
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	// Package Spring Boot BootJar(s), layered dist, or dev-launch if requested
	if !failedAny && (opts.PackageBoot || opts.PackageDist || opts.WriteDevLaunch) {
		for _, id := range targetOrder {
			m := proj.Modules[id]
			isApp := m.Type == "spring-boot" || m.Type == "app"
			if !isApp && (!opts.WriteDevLaunch || m.LaunchMain == "") {
				continue
			}
			if opts.PackageBoot && m.Type == "spring-boot" {
				bootJar, err := packageSpringBootApp(proj, m, results, &mu, deps, store, pool, opts.NoCache)
				if err != nil {
					results[id].Status = "failed"
					results[id].Error = err.Error()
					failedAny = true
				} else {
					results[id].BootJarPath = bootJar
				}
			}
			if opts.PackageDist && isApp {
				distDir, err := packageLayeredDistApp(proj, m, results, &mu, deps, store, pool, opts.NoCache)
				if err != nil {
					results[id].Status = "failed"
					results[id].Error = err.Error()
					failedAny = true
				} else {
					results[id].DistDir = distDir
				}
			}
			if opts.WriteDevLaunch {
				launch, err := prepareDevLaunch(proj, m, results, &mu, deps, store, pool, opts.NoCache)
				if err != nil {
					results[id].Status = "failed"
					results[id].Error = err.Error()
					failedAny = true
				} else {
					results[id].Launch, results[id].DevLaunchDir = launch, launch.Dir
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
		Deps:        deps,
	}
	for _, r := range results {
		switch r.Status {
		case "built":
			out.Built++
		case "cached":
			out.Cached++
		case "failed":
			out.Failed++
		case "skipped":
			out.Skipped++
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
	maps.Copy(next.Modules, prev.Modules)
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

// buildSingleModule compiles a module. Sources and generated code decide the cache key of a JAR, so one compiled with
// generated code that turns out to be outdated is not wrong, only not the one asked for.
func buildSingleModule(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	deps *maven.Resolution,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	opts BuildOptions,
) *ModuleResult {
	start := time.Now()
	for {
		var confirm func() (bool, []worker.Diagnostic, error)
		res := compileModule(proj, m, results, mu, deps, store, sc, pool, opts, &confirm)
		if confirm != nil {
			same, diags, err := confirm()
			if err != nil {
				res = &ModuleResult{ID: m.ID, Status: "failed", Error: err.Error(), Diagnostics: diags}
			} else if !same {
				continue // now with the right generated code, which the cache has
			}
		}
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
}

func compileModule(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	deps *maven.Resolution,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	opts BuildOptions,
	confirm *func() (bool, []worker.Diagnostic, error),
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
	vevKtDir, vevManifest, err := RunModuleVev(proj, m, deps, store, sc, pool, opts.NoCache)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	// Step B: Module [[generators]] (quiz-data, graphql, java-exec, exec)
	tool := func(roots []string) ([]string, string, error) { return ToolPath(proj, results, mu, deps, roots) }
	genKtDirs, genJavaDirs, genResDirs, err := generators.RunAll(proj, m, tool, store, sc, pool, opts.NoCache)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	// Compute compile classpath (Maven + upstream project JARs + upstream ABI hashes)
	cpJars, _, abiInputs, mavenKey, err := ComputeClasspath(proj, m, results, mu, deps, "compile")
	if err != nil {
		return failMod(err.Error(), nil)
	}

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

	// What ships is always compiled from scratch. Packaged applications use neither incremental compilation nor
	// generated code from sources that merely declare the same.
	scratch := opts.Scratch || opts.PackageDist || opts.PackageBoot

	// Step C: KSP2 (Thim + Riss + generic [ksp])
	routeJars, routeKey := routeSources(proj, m, results, mu)
	kspOut, kspDiags, err := RunModuleKSP(
		proj, m, ktSrcDirs, javaSrcDirs, cpJars, routeJars, routeKey,
		abiInputs, mavenKey, tool, store, sc, pool, opts.NoCache, scratch,
	)
	if err != nil {
		return failMod(err.Error(), kspDiags)
	}
	if kspOut != nil {
		*confirm = kspOut.confirm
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
	var ktFiles, javaFiles, generatedRes []string
	var collectErr error
	collect := func(into *[]string, dir string, exts ...string) {
		files, err := cache.CollectFiles(dir, []string{"."}, exts)
		collectErr = errors.Join(collectErr, err)
		*into = append(*into, files...)
	}
	for _, d := range ktSrcDirs {
		collect(&ktFiles, d, ".kt")
	}
	for _, d := range javaSrcDirs {
		collect(&javaFiles, d, ".java")
	}
	for _, sd := range m.SrcDirs {
		abs := filepath.Join(m.Dir, sd)
		if strings.Contains(sd, "kotlin") {
			collect(&javaFiles, abs, ".java")
		} else {
			collect(&ktFiles, abs, ".kt")
		}
	}
	ktFiles = uniqueSorted(ktFiles)
	javaFiles = uniqueSorted(javaFiles)

	resFiles, err := cache.CollectFiles(m.Dir, m.ResourceDirs, nil)
	if err != nil {
		return failMod(err.Error(), nil)
	}
	for _, rd := range extraResDirs {
		collect(&generatedRes, rd)
	}
	if collectErr != nil {
		return failMod(collectErr.Error(), nil)
	}
	resFiles = append(resFiles, generatedRes...)
	resFiles = uniqueSorted(resFiles)

	if len(ktFiles) == 0 && len(javaFiles) == 0 && len(resFiles) == 0 && len(m.ResourcePaths) == 0 {
		return &ModuleResult{
			ID:              m.ID,
			Status:          "empty",
			VevManifestPath: vevManifest,
			DurationMs:      time.Since(mStart).Milliseconds(),
		}
	}

	compiler, err := ModuleCompilerInputs(proj, m, deps, tool)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	// Resource exclusions (include Thim template/i18n exclusions automatically!)
	resExcludes := append([]string{}, m.ResourceExcludes...)
	if m.Thim != nil && m.Thim.Enabled {
		resExcludes = append(resExcludes, "i18n/")
		if config.BoolVal(m.Thim.StrictTemplates, true) {
			resExcludes = append(resExcludes, "templates/")
		}
	}

	outJar := filepath.Join(proj.RootDir, ".smie", "out", safeName(m.ID)+".jar")
	jar := worker.JarOptions{Main: m.Main, Paths: map[string]string{}}
	for from, to := range m.ResourcePaths {
		jar.Paths[proj.Path(m, from)] = to
	}
	if m.Published {
		// Users of a library get its version, licence and small downloads. Everything else is packed for speed.
		jar.Title, jar.Version, jar.Compress = proj.ArtifactTitle(m), proj.Version, true
		for _, name := range []string{"LICENSE", "NOTICE"} {
			path := filepath.Join(proj.RootDir, name)
			if _, err := os.Stat(path); err == nil {
				jar.Paths[path] = "META-INF/" + name
			}
		}
	}
	var jarKey strings.Builder
	jarKey.WriteString(fmt.Sprint(jar.Title, "|", jar.Version, "|", jar.Compress))
	if m.Published {
		jarKey.WriteString("|streamable") // published JARs built before 2.3.3 are not
	}
	for _, from := range sortedKeys(jar.Paths) {
		files, err := cache.CollectFiles(from, []string{"."}, nil)
		if info, statErr := os.Stat(from); statErr != nil {
			return failMod("resource_paths: "+statErr.Error(), nil)
		} else if !info.IsDir() {
			files, err = []string{from}, nil
		}
		if err != nil {
			return failMod(err.Error(), nil)
		}
		resFiles = append(resFiles, files...)
		rel, _ := filepath.Rel(proj.RootDir, from)
		jarKey.WriteString("|" + rel + "=" + jar.Paths[from])
	}

	components := map[string]string{
		"v":            "2",
		"module":       m.ID,
		"kotlin_name":  KotlinModuleName(proj, m),
		"resources":    strings.Join(m.ResourceDirs, "|"),
		"kotlin":       proj.Kotlin,
		"jvm":          config.JVMTarget,
		"main":         m.Main,
		"kotlin_args":  strings.Join(m.KotlinArgs, "|"),
		"javac_args":   strings.Join(m.JavacArgs, "|"),
		"plugins":      compiler.PluginKey,
		"ap_cp":        compiler.ProcessorKey,
		"res_excludes": strings.Join(resExcludes, "|"),
		"jar":          jarKey.String(),
		"abi_inputs":   abiInputs,
		"maven_deps":   mavenKey,
	}

	allFiles := make([]string, 0, len(ktFiles)+len(javaFiles)+len(resFiles))
	allFiles = append(allFiles, ktFiles...)
	allFiles = append(allFiles, javaFiles...)
	allFiles = append(allFiles, resFiles...)

	key, err := sc.ComputeKeyFast(components, proj.RootDir, allFiles)
	if err != nil {
		return failMod(err.Error(), nil)
	}

	keys := []string{key}
	if !scratch {
		keys = append(keys, cache.Key("incremental", key))
	}
	_, statErr := os.Stat(outJar)
	edited := statErr == nil // built in this checkout before, so this is an edit
	for _, key := range keys {
		if opts.NoCache {
			break
		}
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

	classesDir, err := TempDir(proj, "classes")
	if err != nil {
		return failMod(err.Error(), nil)
	}
	defer os.RemoveAll(classesDir)

	var warnings []worker.Diagnostic
	classesDirs := []string{classesDir}
	var inc *incremental
	if len(ktFiles) > 0 || len(javaFiles) > 0 {
		req := worker.CompileRequest{
			KtFiles:            ktFiles,
			JavaFiles:          javaFiles,
			Classpath:          cpJars,
			ProcessorClasspath: compiler.ProcessorCp,
			KotlinArgs:         compiler.KotlinArgs,
			JavacArgs:          m.JavacArgs,
			OutDir:             classesDir,
			ModuleName:         KotlinModuleName(proj, m),
		}
		if edited && len(keys) > 1 && !opts.NoCache && len(ktFiles) >= incrementalMinFiles {
			settings := cache.Key("incremental", worker.CodeID(), proj.Kotlin, req.ModuleName, compiler.PluginKey, strings.Join(req.KotlinArgs, "\x00"))
			if inc, err = takeIncremental(proj, m, settings); err != nil {
				return failMod(err.Error(), nil)
			}
		}
		if inc != nil {
			defer inc.close()
			req.StateDir, req.RootDir = inc.dir, proj.RootDir
			if req.Snapshots, err = classpathSnapshots(proj, pool, store, sc, cpJars); err != nil {
				return failMod(err.Error(), nil)
			}
			key = keys[1]
			classesDirs = append(classesDirs, inc.classes())
			if len(javaFiles) > 0 && len(req.ProcessorClasspath) == 0 {
				req.JavaKey = cache.Key("java", abiInputs, mavenKey, strings.Join(req.JavacArgs, "\x00"))
				classesDirs = append(classesDirs, inc.javaClasses())
			}
		}
		resp, err := pool.Compile(req)
		if err != nil {
			return failMod(err.Error(), nil)
		}
		if !resp.OK {
			if inc != nil && resp.Error == "" {
				// The compiler has put back the classes from before the error, so the next edit is incremental too.
				if err := inc.keep(); err != nil {
					return failMod(err.Error(), nil)
				}
			}
			errMsg := resp.Error
			if errMsg == "" {
				errMsg = "compilation failed"
			}
			return failMod(errMsg, resp.Diagnostics)
		}
		warnings = resp.Diagnostics
	}

	var absResDirs []string
	for _, rd := range m.ResourceDirs {
		absResDirs = append(absResDirs, filepath.Join(m.Dir, rd))
	}
	if err := worker.PackageJar(outJar, classesDirs, absResDirs, resExcludes, extraResDirs, jar); err != nil {
		return failMod(err.Error(), nil)
	}

	if inc != nil {
		if err := inc.keep(); err != nil {
			return failMod(err.Error(), nil)
		}
	}

	abiHash, err := abi.HashJarABI(outJar)
	if err != nil {
		return failMod(err.Error(), nil)
	}
	if err := sc.CheckUnchanged(allFiles); err != nil {
		return failMod(err.Error(), nil)
	}
	if err := store.Overwrite(opts.NoCache).PutJar(key, m.ID, outJar, abiHash, components); err != nil {
		return failMod(err.Error(), nil)
	}

	return &ModuleResult{
		ID:              m.ID,
		Status:          "built",
		CacheKey:        key,
		ABISHA256:       abiHash,
		JarPath:         outJar,
		CachedJarPath:   store.JarPath(key),
		VevManifestPath: vevManifest,
		Diagnostics:     warnings,
		DurationMs:      time.Since(mStart).Milliseconds(),
	}
}

// routeSources returns the JARs of every module the application consists of, and a fingerprint of their signatures.
// Thim reads controllers' routes from them. That includes modules only present at run time.
func routeSources(proj *config.Project, m *config.Module, results map[string]*ModuleResult, mu *sync.Mutex) (jars []string, key string) {
	if m.Thim == nil || !m.Thim.Enabled {
		return nil, ""
	}
	seen := map[string]bool{m.ID: true}
	queue := append(append([]string{}, m.ProjectDeps...), m.RuntimeProjectDeps...)
	var parts []string
	for len(queue) > 0 {
		id := strings.TrimPrefix(queue[0], ":")
		queue = queue[1:]
		dep := proj.Modules[id]
		if seen[id] || dep == nil {
			continue
		}
		seen[id] = true
		queue = append(append(queue, dep.ProjectDeps...), dep.RuntimeProjectDeps...)
		mu.Lock()
		res := results[id]
		mu.Unlock()
		if res != nil && res.CachedJarPath != "" {
			jars = append(jars, res.CachedJarPath)
			parts = append(parts, id+"="+res.ABISHA256)
		}
	}
	sort.Strings(parts)
	return jars, cache.Key(parts...)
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
	h := cache.NewKey()
	h.Write([]byte("spring-index:v1\n"))
	h.Write([]byte("app=" + appRes.CacheKey + "\n"))
	h.Write([]byte("deps=" + runtimeKeys + "\n"))
	idxKey := hex.EncodeToString(h.Sum(nil))

	if !noCache && store.GetBlob(idxKey, springIdxPath) {
		return springIdxPath, idxKey, nil
	}
	// The current index may share its file with the cache, so it is replaced and never written to.
	tmpDir, err := TempDir(proj, "spring-index")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmpDir)
	tmp := filepath.Join(tmpDir, "spring.components")
	allProjectJars := append([]string{appRes.JarPath}, projJars...)
	resp, err := pool.GenerateSpringIndex(allProjectJars, tmp)
	if err != nil {
		return "", "", fmt.Errorf("generate spring.components: %w", err)
	}
	if !resp.OK {
		return "", "", fmt.Errorf("generate spring.components: %s", formatRespError(resp))
	}
	if err := store.Overwrite(noCache).PutBlob(idxKey, tmp); err != nil {
		return "", "", err
	}
	if !store.GetBlob(idxKey, springIdxPath) {
		return "", "", fmt.Errorf("could not write %s", springIdxPath)
	}
	return springIdxPath, idxKey, nil
}

func packageSpringBootApp(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	deps *maven.Resolution,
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

	loaderTools, err := deps.ToolClasspath(bootLoaderTool(proj)...)
	if err != nil {
		return "", err
	}
	loaderToolsJar := loaderTools[0].Path

	runtimeJars, projJars, runtimeKeys, _, err := ComputeClasspath(proj, m, results, mu, deps, "runtime")
	if err != nil {
		return "", err
	}

	springIdxPath, _, err := ensureSpringIndex(proj, m, appRes, projJars, runtimeKeys, store, pool, noCache)
	if err != nil {
		return "", err
	}

	runtimeJars, err = withoutBuildOnlyJars(runtimeJars)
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

	return bootJarPath, nil
}

func packageLayeredDistApp(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	deps *maven.Resolution,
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

	runtimeJars, projJars, runtimeKeys, mavenKey, err := ComputeClasspath(proj, m, results, mu, deps, "runtime")
	if err != nil {
		return "", err
	}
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

	if externalJars, err = withoutBuildOnlyJars(externalJars); err != nil {
		return "", err
	}

	springIdxPath, springIdxKey, err := ensureSpringIndex(proj, m, appRes, projJars, runtimeKeys, store, pool, noCache)
	if err != nil {
		return "", err
	}

	distKey := ""
	if !noCache {
		dh := cache.NewKey()
		dh.Write([]byte("dist:v1\n"))
		dh.Write([]byte("app=" + appRes.CacheKey + "\n"))
		dh.Write([]byte("main=" + m.Main + "\n"))
		dh.Write([]byte("ver=" + proj.Version + "\n"))
		dh.Write([]byte("sidx=" + springIdxKey + "\n"))
		dh.Write([]byte("proj=" + runtimeKeys + "\n"))
		dh.Write([]byte("mvn=" + mavenKey + "\n"))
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
		cache.Copy,
	); err != nil {
		return "", err
	}

	return distDir, nil
}

// withoutBuildOnlyJars drops the JARs Spring Boot marks as not meant for packaging: starters, which are empty, and
// annotation processors and development tools.
func withoutBuildOnlyJars(jars []string) ([]string, error) {
	var out []string
	for _, j := range jars {
		kind, err := worker.ManifestValue(j, "Spring-Boot-Jar-Type")
		if err != nil {
			return nil, err
		}
		if kind == "" {
			out = append(out, j)
		}
	}
	return out, nil
}

func prepareDevLaunch(
	proj *config.Project,
	m *config.Module,
	results map[string]*ModuleResult,
	mu *sync.Mutex,
	deps *maven.Resolution,
	store *cache.Store,
	pool *worker.Pool,
	noCache bool,
) (*Launch, error) {
	appRes := results[m.ID]
	if appRes == nil || appRes.JarPath == "" {
		return nil, fmt.Errorf("app %s has no compiled JAR", m.ID)
	}
	if m.LaunchMain == "" {
		return nil, fmt.Errorf("app %s has no main class configured", m.ID)
	}
	runtimeJars, projJars, runtimeKeys, _, err := ComputeClasspath(proj, m, results, mu, deps, "runtime")
	if err != nil {
		return nil, err
	}
	springIdxPath, _, err := ensureSpringIndex(proj, m, appRes, projJars, runtimeKeys, store, pool, noCache)
	if err != nil {
		return nil, err
	}
	if len(m.DevMaven) > 0 {
		shipped := map[string]bool{}
		for _, j := range runtimeJars {
			shipped[artifactDir(j)] = true
		}
		arts, err := deps.Classpath(m.DevMaven, maven.Runtime, sortedKeys(m.Exclude), true)
		if err != nil {
			return nil, fmt.Errorf("module %s: dev dependencies: %w", m.ID, err)
		}
		for _, p := range artifactPaths(arts) {
			if !shipped[artifactDir(p)] {
				runtimeJars = append(runtimeJars, p)
			}
		}
	}
	return writeDevLaunch(proj, m, appRes.JarPath, springIdxPath, runtimeJars)
}

// Launch is a command that starts an application from the worktree. Tools read it from .smie/dev-launch.
type Launch struct {
	Dir         string            `json:"-"`
	Java        string            `json:"java"`
	Environment map[string]string `json:"environment"`
	Directory   string            `json:"directory"`
}

func (l *Launch) argsFile() string { return filepath.Join(l.Dir, "java.args") }

// Exec replaces this process with the application.
func (l *Launch) Exec(args []string) error {
	env := os.Environ()
	for k, v := range l.Environment {
		if _, set := os.LookupEnv(k); !set {
			env = append(env, k+"="+v)
		}
	}
	if err := os.Chdir(l.Directory); err != nil {
		return err
	}
	return syscall.Exec(l.Java, append([]string{l.Java, "@" + l.argsFile()}, args...), env)
}

// artifactDir identifies a library regardless of its version: <repo>/<group>/<artifact>.
func artifactDir(jar string) string { return filepath.Dir(filepath.Dir(jar)) }

func writeDevLaunch(proj *config.Project, m *config.Module, appJar, springIdxPath string, runtimeJars []string) (*Launch, error) {
	jdk, err := worker.FindJDK()
	if err != nil {
		return nil, err
	}
	dev := m.Dev
	if dev == nil {
		dev = &config.DevConfig{}
	}
	launch := &Launch{
		Dir:         filepath.Join(proj.RootDir, ".smie", "dev-launch", safeName(m.ID)),
		Java:        jdk.Tool("java"),
		Environment: map[string]string{},
		Directory:   m.Dir,
	}
	expand := func(s string) string { return strings.ReplaceAll(s, "$ROOT", proj.RootDir) }
	if dev.WorkingDir != "" {
		launch.Directory = filepath.Clean(expand(dev.WorkingDir))
	}
	if m.Type == "spring-boot" {
		launch.Environment["SPRING_PROFILES_ACTIVE"] = "dev"
	}
	for k, v := range dev.Env {
		v = expand(v)
		if path, ok := strings.CutPrefix(v, "@"); ok {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("module %s: dev.env.%s: %w", m.ID, k, err)
			}
			v = string(b)
		}
		launch.Environment[k] = v
	}

	var cp []string
	for _, dir := range dev.Classpath {
		dir = filepath.Clean(expand(dir))
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("module %s: dev.classpath: %w", m.ID, err)
		}
		cp = append(cp, dir)
	}
	if springIdxPath != "" {
		cp = append(cp, filepath.Dir(filepath.Dir(springIdxPath)))
	}
	// Resource directories come before the JAR, so edits to templates and static files show without a build.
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
	args := append([]string{"--enable-preview", "--enable-native-access=ALL-UNNAMED", "--illegal-native-access=deny"}, dev.JVMArgs...)
	args = append(args, "-cp", strings.Join(cp, string(os.PathListSeparator)), m.LaunchMain)
	var lines strings.Builder
	for _, a := range args {
		fmt.Fprintf(&lines, "%q\n", a)
	}
	meta, err := json.MarshalIndent(launch, "", "  ")
	if err != nil {
		return nil, err
	}
	return launch, errors.Join(
		os.MkdirAll(launch.Dir, 0o755),
		os.WriteFile(launch.argsFile(), []byte(lines.String()), 0o644),
		os.WriteFile(filepath.Join(launch.Dir, "launch.json"), meta, 0o600),
	)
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
	deps *maven.Resolution,
	mode string,
) (jars []string, projectDepJars []string, depKeys string, mavenKey string, err error) {
	seenJars := make(map[string]bool)
	var roots []string
	var keyParts []string
	isRuntime := mode == "runtime" || mode == "test"
	isTest := mode == "test"

	exclude := sortedKeys(m.Exclude)
	if isRuntime {
		exclude = append(exclude, sortedKeys(m.RuntimeExclude)...)
	}
	addMavenRoot := func(coord string) { roots = append(roots, coord) }

	addMavenRoot(stdlib(proj))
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
	scope := maven.Compile
	if isRuntime {
		scope = maven.Runtime
	}
	arts, err := deps.Classpath(roots, scope, exclude, isTest)
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("module %s: %w", m.ID, err)
	}
	return append(artifactPaths(arts), jars...), projectDepJars, strings.Join(keyParts, ";"), artifactsKey(arts), nil
}

func PluginArtifactCoord(name, kotlinVer string) (string, bool) {
	switch name {
	case "spring":
		return "org.jetbrains.kotlin:kotlin-allopen-compiler-plugin-embeddable:" + kotlinVer, true
	case "noarg":
		return "org.jetbrains.kotlin:kotlin-noarg-compiler-plugin-embeddable:" + kotlinVer, true
	case "serialization":
		return "org.jetbrains.kotlin:kotlin-serialization-compiler-plugin-embeddable:" + kotlinVer, true
	default:
		if strings.Contains(name, ":") {
			return name, true
		}
		return "", false
	}
}

// TempDir returns a fresh directory for one build step. Steps never write where an earlier build may have written: a
// request from an interrupted build can still be running in the shared worker.
func TempDir(proj *config.Project, prefix string) (string, error) {
	root := filepath.Join(proj.RootDir, ".smie", "tmp")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(root, prefix+"-*")
}

func errorf(format string, args ...any) error { return fmt.Errorf(format, args...) }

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
		for _, dep := range m.ToolModules() {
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

// AffectedModules returns the modules whose build or tests can turn out differently after the given files changed, in
// build order. Paths are absolute.
func AffectedModules(proj *config.Project, changed []string) []string {
	affected := map[string]bool{}
	var queue []string
	mark := func(id string) {
		if !affected[id] {
			affected[id] = true
			queue = append(queue, id)
		}
	}
	inputs := map[string][]string{}
	for _, id := range proj.ModuleOrder {
		inputs[id] = moduleInputs(proj, proj.Modules[id])
	}
	for _, f := range changed {
		if dir, name := filepath.Split(f); filepath.Clean(dir) == proj.RootDir && (name == "smie.toml" || name == "smie.lock" || name == "smie.local.toml") {
			return append([]string{}, proj.ModuleOrder...)
		}
		// A file belongs to the innermost module that contains it, and to every module that names it as an input.
		owner := ""
		for _, id := range proj.ModuleOrder {
			if under(proj.Modules[id].Dir, f) && (owner == "" || len(proj.Modules[id].Dir) > len(proj.Modules[owner].Dir)) {
				owner = id
			}
			for _, in := range inputs[id] {
				if under(in, f) {
					mark(id)
				}
			}
		}
		if owner != "" {
			mark(owner)
		}
	}

	dependents := map[string][]string{}
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		deps := [][]string{m.ProjectDeps, m.RuntimeProjectDeps, m.TestProjectDeps, m.ToolModules()}
		for _, list := range deps {
			for _, d := range list {
				d = strings.TrimPrefix(d, ":")
				dependents[d] = append(dependents[d], id)
			}
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, d := range dependents[id] {
			mark(d)
		}
	}
	out := []string{}
	for _, id := range proj.ModuleOrder {
		if affected[id] {
			out = append(out, id)
		}
	}
	return out
}

func under(dir, file string) bool {
	return file == dir || strings.HasPrefix(file, dir+string(filepath.Separator))
}

// moduleInputs lists the files and directories a module reads that may lie outside its own directory.
func moduleInputs(proj *config.Project, m *config.Module) []string {
	var out []string
	if v := m.Vev; v != nil {
		out = append(out, proj.Path(m, v.Migrations), proj.Path(m, v.Queries))
		if v.Fixtures != "" {
			out = append(out, proj.Path(m, v.Fixtures))
		}
	}
	if t := m.Thim; t != nil {
		out = append(out, proj.Path(m, t.Templates), proj.Path(m, t.Messages))
	}
	if r := m.Riss; r != nil {
		for _, f := range []string{r.LintBannedNamesFile, r.LintBaseline} {
			if f != "" {
				out = append(out, proj.Path(m, f))
			}
		}
	}
	for _, g := range m.Generators {
		out = append(out, generators.Inputs(proj, m, g)...)
	}
	if m.KSP != nil {
		for _, in := range m.KSP.Inputs {
			out = append(out, proj.Path(m, in))
		}
	}
	for _, in := range m.TestInputs {
		out = append(out, proj.Path(m, in))
	}
	for from := range m.ResourcePaths {
		out = append(out, proj.Path(m, from))
	}
	return out
}
