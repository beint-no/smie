package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

type CheckItemResult struct {
	Name       string `json:"name"`
	Module     string `json:"module,omitempty"`
	Status     string `json:"status"` // "passed", "cached", "failed"
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

type CheckSummary struct {
	OK         bool              `json:"ok"`
	DurationMs int64             `json:"duration_ms"`
	Passed     int               `json:"passed"`
	Failed     int               `json:"failed"`
	Results    []CheckItemResult `json:"results"`
}

// RunAll executes all workspace and module verification checks after a successful build
// with full CAS caching so warm no-op checks complete in milliseconds.
func RunAll(proj *config.Project, buildRes *graph.BuildResult, jobs int, noCache bool) (*CheckSummary, error) {
	start := time.Now()
	if jobs <= 0 {
		jobs = 8
	}

	compilerCp, err := graph.CompilerClasspath(proj, buildRes.Deps)
	if err != nil {
		return nil, err
	}
	pool := worker.NewPool(compilerCp, jobs)
	defer pool.Close()

	store := cache.NewStore()
	sc := cache.LoadStatCache(proj.RootDir)
	defer sc.Save()

	var mu sync.Mutex
	var results []CheckItemResult
	addResult := func(r CheckItemResult) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, jobs)

	var vevCp []string
	var vevKey string
	if proj.Vev != "" {
		if vevCp, vevKey, err = graph.ToolClasspath(buildRes.Deps, graph.VevTool(proj)); err != nil {
			return nil, err
		}
	}

	// 1. Per-module Vev query usage checks (CAS-cached per module JAR key + queriesDir hash)
	var allVevManifests []string
	for _, id := range buildRes.ModuleOrder {
		mr := buildRes.Modules[id]
		if mr != nil && mr.VevManifestPath != "" {
			allVevManifests = append(allVevManifests, mr.VevManifestPath)
		}
		m := proj.Modules[id]
		if m.Vev != nil && m.Vev.Enabled && config.BoolVal(m.Vev.VerifyQueryUsage, true) && mr != nil && mr.JarPath != "" {
			qDir := proj.Path(m, m.Vev.Queries)
			if info, err := os.Stat(qDir); err == nil && info.IsDir() {
				jarPath := mr.JarPath
				if mr.CachedJarPath != "" {
					jarPath = mr.CachedJarPath
				}
				jarKey := mr.CacheKey
				wg.Add(1)
				go func(mod *config.Module, jp, jk, queriesDir string) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					t0 := time.Now()

					qh, err := sc.HashDir(queriesDir)
					if err != nil {
						addResult(CheckItemResult{Name: "vev-query-usage", Module: mod.ID, Status: "failed", Error: err.Error()})
						return
					}
					ck := cache.Key("vev-usage", vevKey, jk, qh, mod.Vev.Package, mod.Vev.ClassName)
					if !noCache && store.Passed(ck) {
						addResult(CheckItemResult{Name: "vev-query-usage", Module: mod.ID, Status: "cached", DurationMs: time.Since(t0).Milliseconds()})
						return
					}

					err = pool.RunTool(vevCp, graph.VevMain, "--mode", "verify-queries", "--classes", jp, "--queries", queriesDir,
						"--package", mod.Vev.Package, "--class", mod.Vev.ClassName, "--root", mod.Dir)
					if err != nil {
						addResult(CheckItemResult{Name: "vev-query-usage", Module: mod.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(t0).Milliseconds()})
						return
					}
					_ = store.PutPassed(ck)
					addResult(CheckItemResult{Name: "vev-query-usage", Module: mod.ID, Status: "passed", DurationMs: time.Since(t0).Milliseconds()})
				}(m, jarPath, jarKey, qDir)
			}
		}
	}

	// 2. Workspace-wide Vev table usage & call-graph checks (on modules with verify_table_usage / verify_call_graph)
	sort.Strings(allVevManifests)
	ranWorkspaceCallGraph := false
	for _, id := range buildRes.ModuleOrder {
		m := proj.Modules[id]
		if m.Vev != nil && m.Vev.VerifyTableUsage && proj.Vev != "" && len(allVevManifests) > 0 {
			wg.Add(1)
			go func(mod *config.Module) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				t0 := time.Now()
				err := runVevTableUsage(proj, mod, vevCp, vevKey, allVevManifests, store, sc, pool, noCache)
				if err != nil {
					addResult(CheckItemResult{Name: "vev-table-usage", Module: mod.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(t0).Milliseconds()})
				} else {
					addResult(CheckItemResult{Name: "vev-table-usage", Module: mod.ID, Status: "passed", DurationMs: time.Since(t0).Milliseconds()})
				}
			}(m)
		}
		if m.Vev != nil && m.Vev.VerifyCallGraph && !ranWorkspaceCallGraph {
			ranWorkspaceCallGraph = true
			wg.Add(1)
			go func(mod *config.Module) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				t0 := time.Now()
				err := runVevCallGraph(vevCp, vevKey, buildRes, mod.Vev.CallGraphPackages, mod.Vev.TenantBinders, store, pool, noCache)
				if err != nil {
					addResult(CheckItemResult{Name: "vev-call-graph", Module: mod.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(t0).Milliseconds()})
				} else {
					addResult(CheckItemResult{Name: "vev-call-graph", Module: mod.ID, Status: "passed", DurationMs: time.Since(t0).Milliseconds()})
				}
			}(m)
		}
	}

	// 2b. Pgway migration verification + SchemaLinter (in-process in SmieWorker, CAS-cached)
	for _, id := range buildRes.ModuleOrder {
		m := proj.Modules[id]
		if m.Pgway != nil && m.Pgway.Enabled && proj.Pgway != "" {
			wg.Add(1)
			go func(mod *config.Module) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				t0 := time.Now()
				if err := runPgwayVerify(proj, mod, buildRes, store, sc, pool, noCache); err != nil {
					addResult(CheckItemResult{Name: "pgway-migrations", Module: mod.ID, Status: "failed", Error: err.Error(), DurationMs: time.Since(t0).Milliseconds()})
				} else {
					addResult(CheckItemResult{Name: "pgway-migrations", Module: mod.ID, Status: "passed", DurationMs: time.Since(t0).Milliseconds()})
				}
			}(m)
		}
	}

	// 2c. Thim workspace-wide verification gates (message usage, icon usage, CSS usage, #id references)
	if hasAnyThimModule(proj, buildRes) {
		thimInputs := collectThimAssetInputs(proj)
		runThimGate := func(name string, fn func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				t0 := time.Now()
				if err := fn(); err != nil {
					addResult(CheckItemResult{Name: name, Status: "failed", Error: err.Error(), DurationMs: time.Since(t0).Milliseconds()})
				} else {
					addResult(CheckItemResult{Name: name, Status: "passed", DurationMs: time.Since(t0).Milliseconds()})
				}
			}()
		}
		jars, jarsKey := collectBuiltJarsAndKey(buildRes, "")
		for check, name := range map[string]string{"messages": "thim-message-usage", "icons": "thim-icon-usage"} {
			runThimGate(name, func() error {
				if len(jars) == 0 {
					return nil
				}
				return runThim(proj, buildRes, store, pool, noCache, jarsKey, append([]string{check}, option("--jar", jars)...)...)
			})
		}
		assets := slices.Concat([]string{"--root", proj.RootDir}, option("--usage", thimInputs.usageFiles), option("--module", thimInputs.moduleSpecs))
		runThimGate("thim-css-usage", func() error {
			if len(thimInputs.moduleSpecs) == 0 {
				return nil
			}
			key, err := thimInputs.key(sc, thimInputs.cssFiles, thimInputs.extraFiles, thimInputs.usageFiles)
			if err != nil {
				return err
			}
			return runThim(proj, buildRes, store, pool, noCache, key, slices.Concat([]string{"css"}, assets, option("--css", thimInputs.cssFiles))...)
		})
		runThimGate("thim-id-references", func() error {
			if len(thimInputs.moduleSpecs) == 0 {
				return nil
			}
			key, err := thimInputs.key(sc, thimInputs.usageFiles)
			if err != nil {
				return err
			}
			return runThim(proj, buildRes, store, pool, noCache, key, append([]string{"ids"}, assets...)...)
		})
	}

	// 3. Workspace-level [[checks]]
	for _, chk := range proj.Checks {
		wg.Add(1)
		go func(c config.CheckConfig) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			var err error
			switch c.Kind {
			case "image-resources":
				err = checkImageResources(proj, c)
			case "conventions":
				err = runConventionsCheck(proj, buildRes, c, store, sc, pool, noCache)
			case "module-deps":
				err = runModuleDepsCheck(proj, buildRes, store, sc, pool, noCache)
			case "agents-api-links":
				err = runAgentsAPILinksCheck(proj, c, store, sc, noCache)
			case "vev-call-graph":
				var prefixes, binders []string
				if p := c.Config["packages"]; p != "" {
					prefixes = splitCSV(p)
				}
				if b := c.Config["tenant_binders"]; b != "" {
					binders = splitCSV(b)
				}
				err = runVevCallGraph(vevCp, vevKey, buildRes, prefixes, binders, store, pool, noCache)
			case "exec":
				err = runExecCheck(proj.RootDir, c)
			default:
				err = fmt.Errorf("unknown check kind %q", c.Kind)
			}
			if err != nil {
				addResult(CheckItemResult{Name: c.Name, Status: "failed", Error: err.Error(), DurationMs: time.Since(t0).Milliseconds()})
			} else {
				addResult(CheckItemResult{Name: c.Name, Status: "passed", DurationMs: time.Since(t0).Milliseconds()})
			}
		}(chk)
	}

	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		if results[i].Module != results[j].Module {
			return results[i].Module < results[j].Module
		}
		return results[i].Name < results[j].Name
	})

	sum := &CheckSummary{
		OK:         true,
		DurationMs: time.Since(start).Milliseconds(),
		Results:    results,
	}
	for _, r := range results {
		if r.Status == "failed" {
			sum.OK = false
			sum.Failed++
		} else {
			sum.Passed++
		}
	}
	return sum, nil
}

func runVevCallGraph(
	vevCp []string,
	vevKey string,
	buildRes *graph.BuildResult,
	prefixes []string,
	tenantBinders []string,
	store *cache.Store,
	pool *worker.Pool,
	noCache bool,
) error {
	h := cache.NewKey()
	if len(vevCp) == 0 {
		return errors.New("the call-graph check needs vev in [workspace]")
	}
	h.Write([]byte("vev-call-graph:v1\nvev=" + vevKey + "\n"))
	h.Write([]byte("prefixes=" + strings.Join(prefixes, ",") + "\n"))
	h.Write([]byte("binders=" + strings.Join(tenantBinders, ",") + "\n"))

	var jars []string
	for _, id := range buildRes.ModuleOrder {
		if mr := buildRes.Modules[id]; mr != nil && mr.JarPath != "" {
			jp := mr.JarPath
			if mr.CachedJarPath != "" {
				jp = mr.CachedJarPath
			}
			jars = append(jars, jp)
			h.Write([]byte(id + "=" + mr.CacheKey + "\n"))
		}
	}
	if len(jars) == 0 {
		return nil
	}
	cacheKey := hex.EncodeToString(h.Sum(nil))
	if !noCache && store.Passed(cacheKey) {
		return nil
	}

	err := pool.RunTool(vevCp, graph.VevMain, "--mode", "verify-calls", "--classes", strings.Join(jars, string(os.PathListSeparator)),
		"--packages", strings.Join(prefixes, ","), "--tenant-binders", strings.Join(tenantBinders, ","))
	if err != nil {
		return err
	}
	_ = store.PutPassed(cacheKey)
	return nil
}

func runVevTableUsage(
	proj *config.Project,
	m *config.Module,
	vevCp []string,
	vevKey string,
	manifests []string,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) error {
	_, pgVer, err := pgcluster.FindPostgres19Bin()
	if err != nil {
		return err
	}
	migDir := proj.Path(m, m.Vev.Migrations)
	migHash, err := sc.HashDir(migDir)
	if err != nil {
		return err
	}

	schemas := m.Vev.Schemas
	if len(schemas) == 0 {
		schemas = []string{"public"}
	}

	// CAS cache key for vev-table-usage
	kh := cache.NewKey()
	kh.Write([]byte("vev-table-usage:v1\n"))
	kh.Write([]byte("pg=" + pgVer + "\n"))
	kh.Write([]byte("vev=" + vevKey + "\n"))
	kh.Write([]byte("mig=" + migHash + "\n"))
	kh.Write([]byte("schemas=" + strings.Join(schemas, ",") + "\n"))
	kh.Write([]byte("ignore=" + strings.Join(m.Vev.IgnoredTables, ",") + "\n"))
	for _, mf := range manifests {
		mh, err := sc.HashFile(mf)
		if err != nil {
			return err
		}
		kh.Write([]byte(filepath.Base(filepath.Dir(mf)) + "=" + mh + "\n"))
	}
	cacheKey := hex.EncodeToString(kh.Sum(nil))
	if !noCache && store.Passed(cacheKey) {
		return nil
	}

	sh := sha256.New()
	sh.Write([]byte(pgVer + "\n" + migHash + "\nnone"))
	dbName := "vev_" + hex.EncodeToString(sh.Sum(nil))[:24]

	pgInfo, err := pgcluster.WithMigratedDatabase(dbName, func(info pgcluster.Info) error {
		return pool.RunTool(vevCp, graph.VevMain,
			"--mode", "migrate",
			"--migrations", migDir,
			"--url", info.MaintenanceURL(),
			"--user", info.User,
			"--password", info.Password,
			"--database", dbName)
	})
	if err != nil {
		return err
	}

	manifestListFile := filepath.Join(proj.RootDir, ".smie", "vev", "manifests-"+strings.ReplaceAll(m.ID, ":", "__")+".txt")
	if err := errors.Join(os.MkdirAll(filepath.Dir(manifestListFile), 0o755), os.WriteFile(manifestListFile, []byte(strings.Join(manifests, "\n")+"\n"), 0o644)); err != nil {
		return err
	}

	reportFile := filepath.Join(proj.RootDir, ".smie", "reports", "vev-table-usage-"+strings.ReplaceAll(m.ID, ":", "__")+".txt")
	_ = os.MkdirAll(filepath.Dir(reportFile), 0o755)

	args := []string{
		"--mode", "verify-tables",
		"--manifests-file", manifestListFile,
		"--schemas", strings.Join(schemas, ","),
		"--report", reportFile,
		"--url", pgInfo.MaintenanceURL(),
		"--user", pgInfo.User,
		"--password", pgInfo.Password,
		"--database", dbName,
	}
	if len(m.Vev.IgnoredTables) > 0 {
		args = append(args, "--ignore-tables", strings.Join(m.Vev.IgnoredTables, ","))
	}
	if err := pool.RunTool(vevCp, graph.VevMain, args...); err != nil {
		return err
	}
	report, err := os.ReadFile(reportFile)
	if err != nil {
		return err
	}
	if strings.HasPrefix(string(report), "tables=0\n") {
		return fmt.Errorf("found no tables in schema %s after running %s, so nothing was checked", strings.Join(schemas, ", "), migDir)
	}
	_ = store.PutPassed(cacheKey)
	return nil
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

var (
	reImagePath = regexp.MustCompile(`(?m)^\s*(?:-\s*)?e?ip:\s*(.*?)\s*$`)
	reAnimPath  = regexp.MustCompile(`(?m)^\s*(?:-\s*)?qa_a:\s*(.*?)\s*$`)
)

func checkImageResources(proj *config.Project, chk config.CheckConfig) error {
	staticRoot := filepath.Join(proj.RootDir, chk.Config["static_root"])
	quizRoot := filepath.Join(proj.RootDir, chk.Config["quiz_data_root"])

	avail := make(map[string]bool)
	availLower := make(map[string]string)
	err := filepath.WalkDir(staticRoot, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(staticRoot, p)
		rel = filepath.ToSlash(rel)
		avail[rel] = true
		availLower[strings.ToLower(rel)] = rel
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk static root %s: %w", staticRoot, err)
	}

	var missing []string
	seenMissing := make(map[string]bool)
	recordMissing := func(src, expected string) {
		msg := fmt.Sprintf("%s -> %s", src, expected)
		if actual, ok := availLower[strings.ToLower(expected)]; ok {
			msg = fmt.Sprintf("%s -> %s (case mismatch, actual file: %s)", src, expected, actual)
		}
		if !seenMissing[msg] {
			seenMissing[msg] = true
			missing = append(missing, msg)
		}
	}

	err = filepath.WalkDir(quizRoot, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() || !strings.HasSuffix(de.Name(), ".yaml") {
			return err
		}
		relSrc, _ := filepath.Rel(proj.RootDir, p)
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		text := string(raw)
		for _, m := range reImagePath.FindAllStringSubmatch(text, -1) {
			val := strings.Trim(strings.TrimSpace(m[1]), `"'`)
			if val == "" {
				continue
			}
			norm := strings.TrimPrefix(strings.TrimPrefix(val, "/"), "static/")
			expected := norm
			if strings.HasSuffix(norm, ".md") {
				expected = "tables/" + norm
			}
			if !avail[expected] {
				recordMissing(relSrc, expected)
			}
		}
		for _, m := range reAnimPath.FindAllStringSubmatch(text, -1) {
			val := strings.Trim(strings.TrimSpace(m[1]), `"'`)
			if val == "" {
				continue
			}
			norm := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(val, "/"), "static/"), "animation/")
			expected := "animation/" + norm
			if !avail[expected] {
				recordMissing(relSrc, expected)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing image resources:\n%s", strings.Join(missing, "\n"))
	}
	return nil
}

func runExecCheck(rootDir string, chk config.CheckConfig) error {
	if len(chk.Args) == 0 {
		return fmt.Errorf("exec check %q requires args", chk.Name)
	}
	cmd := exec.Command(chk.Args[0], chk.Args[1:]...)
	cmd.Dir = rootDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v\n%s", err, string(out))
	}
	return nil
}
