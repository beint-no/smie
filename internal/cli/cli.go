package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/checks"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/importer"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/runner"
	"github.com/beint-no/smie/internal/worker"
)

var Version = "1.2.0"

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func Run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "build", "b":
		return cmdBuild(rest, false, false, false)
	case "dist":
		return cmdBuild(rest, false, true, false)
	case "boot-jar", "package":
		return cmdBuild(rest, true, false, false)
	case "dev-launch":
		return cmdBuild(rest, false, false, true)
	case "check", "c":
		return cmdCheck(rest)
	case "test", "t":
		return cmdTest(rest)
	case "run", "r":
		return cmdRun(rest)
	case "lock":
		return cmdLock(rest)
	case "explain":
		return cmdExplain(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "cache":
		return cmdCache(rest)
	case "publish":
		return cmdPublish(rest)
	case "bundle":
		return cmdBundle(rest)
	case "graph":
		return cmdGraph(rest)
	case "affected":
		return cmdAffected(rest)
	case "init":
		return cmdInit(rest)
	case "import-gradle":
		return cmdImportGradle(rest)
	case "clean":
		return cmdClean(rest)
	case "worker":
		return cmdWorker(rest)
	case "pg":
		return cmdPg(rest)
	case "version", "--version", "-v":
		fmt.Printf("smie %s\n", Version)
		return 0
	case "help", "--help", "-h":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "smie: unknown command %q\n\n", sub)
		printUsage()
		return 2
	}
}

func printUsage() {
	fmt.Print(`smie - fast, isolated, agent-friendly Kotlin & JDK 27 build tool

Usage:
  smie <command> [options] [targets...]

Commands:
  build, b        Compile modules and package JARs (use --dist or --boot)
  dist            Build and assemble fast layered distribution (Docker/jlink-ready)
  dev-launch      Build and write dev-launch args/metadata (.smie/dev-launch/<mod>/)
  boot-jar        Build modules and package executable Spring Boot BootJar(s)
  check, c        Build and run all verification gates (Vev, Pgway, conventions, module-deps, AgentsAPI)
  test, t         Compile and run JUnit 5 tests (soundly cached per module)
  run, r          Build and run a module's main class
  explain         Explain why a module rebuilt or hit cache in the last build
  doctor          Check JDK 27, PostgreSQL 19, worker, cache, smie.toml, and smie.lock health
  cache           Inspect or prune the global CAS cache (smie cache stats | gc)
  publish         Publish library modules to ~/.m2/repository and ~/.smie/repo (--local)
  bundle          Create a Maven Central Portal upload ZIP bundle (--out, --sign)
  graph           Print the module dependency graph
  affected        List modules affected by git changes
  init            Create a new smie.toml in the current directory
  import-gradle   Convert Gradle build files (reai, utin, eteo, libraries) to smie.toml
  clean           Remove build outputs (.smie/)
  worker          Inspect or stop the shared stateless compiler worker (status | stop)
  pg stop         Stop the shared PostgreSQL 19 build cluster
  version         Print smie version

Common flags (may appear before or after targets):
  --json               Emit structured JSON output (agent-friendly)
  -j, --jobs N         Parallelism (default: CPU count)
  --override G=PATH    Substitute local checkout for Maven group/artifact (repeatable)
  --boot               Package Spring Boot executable JAR(s)
  --dist               Assemble layered distribution (Docker/jlink-ready)
  --no-cache           Bypass local APFS/CAS build cache
  --no-daemon          Use ephemeral compiler JVM instead of shared stateless worker
  --refresh            Refresh Maven dependencies and portable smie.lock
  --affected           Only build/test modules affected by git changes
`)
}

func cmdLock(args []string) int {
	fs := flag.NewFlagSet("lock", flag.ContinueOnError)
	refresh := fs.Bool("refresh", false, "resolve again even when smie.lock is up to date")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(false, err)
	}
	deps, err := maven.ResolveWorkspace(proj.RootDir, graph.WorkspaceRequest(proj), proj.Repositories, lockMode(*refresh, false))
	if err != nil {
		return fail(false, err)
	}
	fmt.Printf("smie.lock is up to date (%d modules)\n", len(deps.Nodes))
	return 0
}

func lockMode(refresh, locked bool) maven.LockMode {
	switch {
	case refresh:
		return maven.RefreshLock
	case locked:
		return maven.RequireLock
	}
	return maven.UpdateLock
}

func defaultJobs() int {
	n := runtime.NumCPU()
	if n < 2 {
		return 2
	}
	return n
}

func reorderFlags(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

func applyOverrideFlags(proj *config.Project, rawOverrides []string) error {
	if len(rawOverrides) == 0 {
		return nil
	}
	if proj.Overrides == nil {
		proj.Overrides = make(map[string]string)
	}
	for _, spec := range rawOverrides {
		k, v, ok := strings.Cut(spec, "=")
		if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return fmt.Errorf("invalid --override %q (expected group=../path)", spec)
		}
		proj.Overrides[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return nil
}

func cmdBuild(args []string, forceBoot, forceDist, forceDevLaunch bool) int {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "base": true, "override": true})
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "jobs", defaultJobs(), "parallel jobs")
	noCache := fs.Bool("no-cache", false, "bypass build cache")
	noDaemon := fs.Bool("no-daemon", false, "disable shared stateless compiler worker")
	refresh := fs.Bool("refresh", false, "resolve dependencies again")
	locked := fs.Bool("locked", false, "fail if smie.lock is out of date")
	boot := fs.Bool("boot", forceBoot, "package Spring Boot BootJar")
	dist := fs.Bool("dist", forceDist, "assemble layered distribution (Docker/jlink-ready)")
	devLaunch := fs.Bool("dev-launch", forceDevLaunch, "write dev-launch metadata")
	affected := fs.Bool("affected", false, "only build git-affected modules")
	baseRef := fs.String("base", "HEAD", "git base ref for --affected")
	var overrides stringSliceFlag
	fs.Var(&overrides, "override", "local override group=../path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *noDaemon {
		os.Setenv("SMIE_NO_DAEMON", "1")
	}

	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}
	if err := applyOverrideFlags(proj, overrides); err != nil {
		return fail(*jsonOut, err)
	}

	targets := fs.Args()
	if *affected {
		changed, err := gitChangedFiles(proj.RootDir, *baseRef)
		if err != nil {
			return fail(*jsonOut, err)
		}
		targets = graph.AffectedModules(proj, changed)
		if len(targets) == 0 {
			if *jsonOut {
				printJSON(map[string]any{"ok": true, "built": 0, "cached": 0, "affected": []string{}})
			} else {
				fmt.Println("No affected modules.")
			}
			return 0
		}
	}

	res, err := graph.Build(proj, graph.BuildOptions{
		Targets:        targets,
		Jobs:           *jobs,
		NoCache:        *noCache,
		Lock:           lockMode(*refresh, *locked),
		PackageBoot:    *boot || forceBoot,
		PackageDist:    *dist || forceDist,
		WriteDevLaunch: *devLaunch || forceDevLaunch,
	})
	if err != nil {
		return fail(*jsonOut, err)
	}

	if *jsonOut {
		printJSON(res)
	} else {
		for _, id := range res.ModuleOrder {
			mr := res.Modules[id]
			if mr.Status == "failed" {
				fmt.Fprintf(os.Stderr, "FAIL %s (%dms)\n", id, mr.DurationMs)
				for _, d := range mr.Diagnostics {
					fmt.Fprintf(os.Stderr, "  %s:%d:%d: %s: %s\n", d.File, d.Line, d.Col, d.Severity, d.Message)
				}
				if mr.Error != "" && len(mr.Diagnostics) == 0 {
					fmt.Fprintf(os.Stderr, "  %s\n", mr.Error)
				}
			} else {
				if mr.BootJarPath != "" {
					fmt.Printf("BOOT %s -> %s\n", id, mr.BootJarPath)
				}
				if mr.DistDir != "" {
					fmt.Printf("DIST %s -> %s\n", id, mr.DistDir)
				}
				if mr.DevLaunchDir != "" {
					fmt.Printf("DEV  %s -> %s\n", id, mr.DevLaunchDir)
				}
			}
		}
		status := "OK"
		if !res.OK {
			status = "FAILED"
		}
		fmt.Printf("smie build %s in %dms (resolve: %dms, built: %d, cached: %d, failed: %d)\n",
			status, res.DurationMs, res.ResolveMs, res.Built, res.Cached, res.Failed)
	}

	if !res.OK {
		return 1
	}
	return 0
}

func cmdCheck(args []string) int {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "override": true})
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "jobs", defaultJobs(), "parallel jobs")
	noCache := fs.Bool("no-cache", false, "bypass build and check caches")
	refresh := fs.Bool("refresh", false, "resolve dependencies again")
	locked := fs.Bool("locked", false, "fail if smie.lock is out of date")
	var overrides stringSliceFlag
	fs.Var(&overrides, "override", "local override group=../path")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}
	if err := applyOverrideFlags(proj, overrides); err != nil {
		return fail(*jsonOut, err)
	}

	buildRes, err := graph.Build(proj, graph.BuildOptions{
		Targets: fs.Args(),
		Jobs:    *jobs,
		NoCache: *noCache,
		Lock:    lockMode(*refresh, *locked),
	})
	if err != nil {
		return fail(*jsonOut, err)
	}
	if !buildRes.OK {
		if *jsonOut {
			printJSON(buildRes)
		} else {
			for _, id := range buildRes.ModuleOrder {
				mr := buildRes.Modules[id]
				if mr.Status == "failed" {
					fmt.Fprintf(os.Stderr, "FAIL %s: %s\n", id, mr.Error)
				}
			}
			fmt.Fprintf(os.Stderr, "build failed; skipping checks\n")
		}
		return 1
	}

	chkRes, err := checks.RunAll(proj, buildRes, *jobs, *noCache)
	if err != nil {
		return fail(*jsonOut, err)
	}

	if *jsonOut {
		printJSON(chkRes)
	} else {
		for _, r := range chkRes.Results {
			if r.Status == "failed" {
				fmt.Fprintf(os.Stderr, "FAIL %s [%s]: %s\n", r.Name, r.Module, r.Error)
			}
		}
		status := "OK"
		if !chkRes.OK {
			status = "FAILED"
		}
		fmt.Printf("smie check %s in %dms (build: %dms, passed: %d, failed: %d)\n",
			status, chkRes.DurationMs, buildRes.DurationMs, chkRes.Passed, chkRes.Failed)
	}
	if !chkRes.OK {
		return 1
	}
	return 0
}

func cmdTest(args []string) int {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "filter": true, "base": true, "override": true})
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "jobs", defaultJobs(), "parallel jobs")
	noCache := fs.Bool("no-cache", false, "bypass cache")
	noDaemon := fs.Bool("no-daemon", false, "disable shared stateless compiler worker")
	refresh := fs.Bool("refresh", false, "resolve dependencies again")
	locked := fs.Bool("locked", false, "fail if smie.lock is out of date")
	filter := fs.String("filter", "", "test classname regex filter")
	affected := fs.Bool("affected", false, "only test git-affected modules")
	baseRef := fs.String("base", "HEAD", "git base ref for --affected")
	var overrides stringSliceFlag
	fs.Var(&overrides, "override", "local override group=../path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *noDaemon {
		os.Setenv("SMIE_NO_DAEMON", "1")
	}

	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}
	if err := applyOverrideFlags(proj, overrides); err != nil {
		return fail(*jsonOut, err)
	}

	targets := fs.Args()
	if *affected {
		changed, err := gitChangedFiles(proj.RootDir, *baseRef)
		if err != nil {
			return fail(*jsonOut, err)
		}
		targets = graph.AffectedModules(proj, changed)
		if len(targets) == 0 {
			if *jsonOut {
				printJSON(map[string]any{"ok": true, "passed": 0, "failed": 0, "affected": []string{}})
			} else {
				fmt.Println("No affected modules.")
			}
			return 0
		}
	}

	suite, err := runner.RunTests(proj, runner.TestOptions{
		Targets: targets,
		Filter:  *filter,
		Jobs:    *jobs,
		NoCache: *noCache,
		Lock:    lockMode(*refresh, *locked),
	})
	if err != nil {
		return fail(*jsonOut, err)
	}

	if *jsonOut {
		printJSON(suite)
	} else {
		for _, f := range suite.Failures {
			fmt.Fprintf(os.Stderr, "FAIL [%s] %s.%s: %s\n", f.Module, f.ClassName, f.TestName, f.Message)
			if f.StackTrace != "" {
				fmt.Fprintf(os.Stderr, "%s\n", f.StackTrace)
			}
		}
		for _, mr := range suite.Modules {
			if mr.Status == "failed" && mr.Error != "" {
				fmt.Fprintf(os.Stderr, "FAIL [%s]: %s\n", mr.Module, mr.Error)
			}
		}
		status := "OK"
		if !suite.OK {
			status = "FAILED"
		}
		fmt.Printf("smie test %s in %dms (passed: %d, failed: %d, skipped: %d, cached: %d)\n",
			status, suite.DurationMs, suite.Passed, suite.Failed, suite.Skipped, suite.Cached)
	}

	if !suite.OK {
		return 1
	}
	return 0
}

func cmdExplain(args []string) int {
	args = reorderFlags(args, map[string]bool{})
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}
	tracePath := filepath.Join(proj.RootDir, ".smie", "last-build.json")
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		return fail(*jsonOut, fmt.Errorf("no build trace found (%s); run `smie build` first", tracePath))
	}
	var trace graph.LastBuildTrace
	if err := json.Unmarshal(raw, &trace); err != nil {
		return fail(*jsonOut, err)
	}

	modID := ""
	if fs.NArg() > 0 {
		modID = strings.TrimPrefix(fs.Arg(0), ":")
	} else {
		// Pick first module that was built (not cached) in the last build
		var ids []string
		for id := range trace.Modules {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if trace.Modules[id].Status == "built" {
				modID = id
				break
			}
		}
		if modID == "" && len(ids) > 0 {
			modID = ids[0]
		}
	}
	rec, ok := trace.Modules[modID]
	if !ok {
		return fail(*jsonOut, fmt.Errorf("module %q not found in last build trace", modID))
	}

	store := cache.NewStore()
	curMeta, _ := store.GetMeta(rec.CacheKey)
	var prevMeta *cache.EntryMeta
	if rec.PrevCacheKey != "" {
		prevMeta, _ = store.GetMeta(rec.PrevCacheKey)
	}

	type compDiff struct {
		Component string `json:"component"`
		Previous  string `json:"previous"`
		Current   string `json:"current"`
	}
	var diffs []compDiff
	if curMeta != nil && prevMeta != nil {
		keys := make(map[string]bool)
		for k := range curMeta.Components {
			keys[k] = true
		}
		for k := range prevMeta.Components {
			keys[k] = true
		}
		var sorted []string
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			if prevMeta.Components[k] != curMeta.Components[k] {
				diffs = append(diffs, compDiff{Component: k, Previous: prevMeta.Components[k], Current: curMeta.Components[k]})
			}
		}
	}

	reason := "cache hit (identical inputs)"
	if rec.Status == "built" {
		if prevMeta == nil {
			reason = "first build (no previous cache entry recorded)"
		} else if len(diffs) > 0 {
			var names []string
			for _, d := range diffs {
				names = append(names, d.Component)
			}
			reason = "input component(s) changed: " + strings.Join(names, ", ")
		} else {
			reason = "module source/resource file content changed (non-component inputs differed)"
		}
	}

	if *jsonOut {
		printJSON(map[string]any{
			"module":         modID,
			"status":         rec.Status,
			"duration_ms":    rec.DurationMs,
			"cache_key":      rec.CacheKey,
			"prev_cache_key": rec.PrevCacheKey,
			"abi_sha256":     rec.ABISHA256,
			"reason":         reason,
			"changed":        diffs,
		})
		return 0
	}

	fmt.Printf("Module:    %s\n", modID)
	fmt.Printf("Status:    %s (%dms)\n", rec.Status, rec.DurationMs)
	fmt.Printf("CacheKey:  %s\n", rec.CacheKey)
	if rec.PrevCacheKey != "" {
		fmt.Printf("PrevKey:   %s\n", rec.PrevCacheKey)
	}
	fmt.Printf("ABI Hash:  %s\n", rec.ABISHA256)
	fmt.Printf("Reason:    %s\n", reason)
	for _, d := range diffs {
		fmt.Printf("  - %s:\n      prev: %s\n      curr: %s\n", d.Component, truncate(d.Previous, 120), truncate(d.Current, 120))
	}
	return 0
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func cmdDoctor(args []string) int {
	args = reorderFlags(args, map[string]bool{})
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	verifyChecksums := fs.Bool("verify-checksums", false, "verify SHA-256 of every JAR in smie.lock")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	type checkItem struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	}
	var items []checkItem
	allOK := true
	add := func(name string, ok bool, detail string) {
		if !ok {
			allOK = false
		}
		items = append(items, checkItem{Name: name, OK: ok, Detail: detail})
	}

	// 1. JDK 27
	javaBin := worker.FindJavaTool("java")
	out, err := exec.Command(javaBin, "-version").CombinedOutput()
	if err != nil {
		add("jdk27", false, fmt.Sprintf("java not found (%v)", err))
	} else {
		firstLine := strings.Split(strings.TrimSpace(string(out)), "\n")[0]
		ok := strings.Contains(string(out), `"27`)
		add("jdk27", ok, firstLine)
	}

	// 2. PostgreSQL 19
	pgBin, pgVer, pgErr := pgcluster.FindPostgres19Bin()
	if pgErr != nil {
		add("postgres19", false, pgErr.Error())
	} else {
		add("postgres19", true, fmt.Sprintf("%s (%s)", pgVer, pgBin))
	}

	// 3. Global CAS cache
	store := cache.NewStore()
	if st, err := store.Stats(); err == nil {
		add("cas_cache", true, fmt.Sprintf("%d entries, %.1f MB (%s)", st.Entries, float64(st.TotalBytes)/(1024*1024), st.Dir))
	} else {
		add("cas_cache", false, err.Error())
	}

	// 4. Current workspace (if inside one)
	kotlinVer := config.DefaultKotlinVersion
	if proj, err := loadProject(); err == nil {
		kotlinVer = proj.Kotlin
		add("workspace", true, fmt.Sprintf("%s (%d modules, kotlin=%s, overrides=%d)", proj.Name, len(proj.ModuleOrder), proj.Kotlin, len(proj.Overrides)))
		deps, err := maven.ResolveWorkspace(proj.RootDir, graph.WorkspaceRequest(proj), proj.Repositories, maven.RequireLock)
		switch {
		case err != nil:
			add("lockfile", false, err.Error())
		case *verifyChecksums:
			checked, problems, err := maven.VerifyLock(proj.RootDir, proj.Repositories)
			if err != nil {
				problems = append(problems, err.Error())
			}
			add("lockfile", len(problems) == 0, strings.Join(append([]string{fmt.Sprintf("verified %d JARs", checked)}, problems...), "; "))
		default:
			add("lockfile", true, fmt.Sprintf("up to date, %d modules", len(deps.Nodes)))
		}
	}

	// 5. Shared worker status
	if st, sock, running := worker.QuerySocketStatus(kotlinVer); running {
		add("worker", true, fmt.Sprintf("running (pid=%.0f, heap=%.0f/%.0fMB, reqs=%.0f, sock=%s)",
			st["pid"], st["heap_used_mb"], st["heap_max_mb"], st["requests"], sock))
	} else {
		add("worker", true, "idle (starts automatically on demand)")
	}

	if *jsonOut {
		printJSON(map[string]any{"ok": allOK, "version": Version, "checks": items})
	} else {
		fmt.Printf("smie doctor (v%s)\n", Version)
		for _, it := range items {
			mark := "OK  "
			if !it.OK {
				mark = "FAIL"
			}
			fmt.Printf("  [%s] %-12s %s\n", mark, it.Name, it.Detail)
		}
	}
	if !allOK {
		return 1
	}
	return 0
}

func cmdCache(args []string) int {
	if len(args) == 0 || args[0] == "stats" {
		rest := args
		if len(rest) > 0 && rest[0] == "stats" {
			rest = rest[1:]
		}
		fs := flag.NewFlagSet("cache stats", flag.ContinueOnError)
		jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		st, err := cache.NewStore().Stats()
		if err != nil {
			return fail(*jsonOut, err)
		}
		if *jsonOut {
			printJSON(st)
		} else {
			fmt.Printf("CAS dir:  %s\n", st.Dir)
			fmt.Printf("Entries:  %d\n", st.Entries)
			fmt.Printf("Size:     %.1f MB\n", float64(st.TotalBytes)/(1024*1024))
			if !st.OldestAt.IsZero() {
				fmt.Printf("Oldest:   %s\n", st.OldestAt.Format(time.RFC3339))
				fmt.Printf("Newest:   %s\n", st.NewestAt.Format(time.RFC3339))
			}
		}
		return 0
	}
	if args[0] == "gc" {
		fs := flag.NewFlagSet("cache gc", flag.ContinueOnError)
		jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
		maxGB := fs.Float64("max-gb", 10.0, "maximum cache size in GB")
		maxAgeDays := fs.Int("max-age-days", 30, "evict entries older than N days (0 to disable)")
		dryRun := fs.Bool("dry-run", false, "preview evictions without deleting")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		maxBytes := int64(*maxGB * 1024 * 1024 * 1024)
		var maxAge time.Duration
		if *maxAgeDays > 0 {
			maxAge = time.Duration(*maxAgeDays) * 24 * time.Hour
		}
		res, err := cache.NewStore().GC(maxBytes, maxAge, *dryRun)
		if err != nil {
			return fail(*jsonOut, err)
		}
		if *jsonOut {
			printJSON(res)
		} else {
			action := "Evicted"
			if res.DryRun {
				action = "Would evict"
			}
			fmt.Printf("%s %d entries (freed %.1f MB, remaining %.1f MB)\n",
				action, res.RemovedEntries, float64(res.FreedBytes)/(1024*1024), float64(res.RemainingBytes)/(1024*1024))
		}
		return 0
	}
	fmt.Println("Usage: smie cache [stats | gc --max-gb 10 --max-age-days 30 --dry-run]")
	return 2
}

func cmdPublish(args []string) int {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true})
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	local := fs.Bool("local", true, "publish to ~/.m2/repository and ~/.smie/repo")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*local {
		fmt.Fprintln(os.Stderr, "use `smie bundle --sign` for Maven Central upload bundles")
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(false, err)
	}
	res, err := graph.Build(proj, graph.BuildOptions{Targets: fs.Args(), Jobs: *jobs})
	if err != nil {
		return fail(false, err)
	}
	if !res.OK {
		return fail(false, fmt.Errorf("build failed; aborting publish"))
	}
	var items []maven.PublishArtifact
	for _, id := range res.ModuleOrder {
		mr := res.Modules[id]
		if mr != nil && mr.JarPath != "" {
			items = append(items, maven.PublishArtifact{Module: proj.Modules[id], JarPath: mr.JarPath})
		}
	}
	published, err := maven.PublishLocal(proj, items, res.Deps)
	if err != nil {
		return fail(false, err)
	}
	for _, coord := range published {
		fmt.Printf("PUBLISHED %s\n", coord)
	}
	return 0
}

func cmdBundle(args []string) int {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "out": true})
	fs := flag.NewFlagSet("bundle", flag.ContinueOnError)
	outZip := fs.String("out", "", "output ZIP bundle path (default .smie/bundle-<name>-<version>.zip)")
	sign := fs.Bool("sign", false, "sign artifacts with gpg --detach-sign")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(false, err)
	}
	res, err := graph.Build(proj, graph.BuildOptions{Targets: fs.Args(), Jobs: *jobs})
	if err != nil {
		return fail(false, err)
	}
	if !res.OK {
		return fail(false, fmt.Errorf("build failed; aborting bundle"))
	}
	var items []maven.PublishArtifact
	for _, id := range res.ModuleOrder {
		mr := res.Modules[id]
		if mr != nil && mr.JarPath != "" {
			items = append(items, maven.PublishArtifact{Module: proj.Modules[id], JarPath: mr.JarPath})
		}
	}
	dest := *outZip
	if dest == "" {
		dest = filepath.Join(proj.RootDir, ".smie", fmt.Sprintf("bundle-%s-%s.zip", proj.Name, proj.Version))
	}
	if err := maven.CreateCentralBundle(proj, items, res.Deps, dest, *sign); err != nil {
		return fail(false, err)
	}
	fmt.Printf("BUNDLE %s (%d module(s))\n", dest, len(items))
	return 0
}

func cmdRun(args []string) int {
	var modID string
	var extraArgs []string
	for i, a := range args {
		if a == "--" {
			extraArgs = args[i+1:]
			break
		}
		if modID == "" && !strings.HasPrefix(a, "-") {
			modID = a
		} else {
			extraArgs = append(extraArgs, a)
		}
	}
	proj, err := loadProject()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if err := runner.RunMain(proj, modID, extraArgs); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func cmdGraph(args []string) int {
	fs := flag.NewFlagSet("graph", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}

	if *jsonOut {
		nodes := make(map[string]map[string]any, len(proj.ModuleOrder))
		for _, id := range proj.ModuleOrder {
			m := proj.Modules[id]
			nodes[id] = map[string]any{
				"type":                 m.Type,
				"project_deps":         m.ProjectDeps,
				"runtime_project_deps": m.RuntimeProjectDeps,
				"maven_deps":           m.MavenDeps,
				"vev":                  m.Vev != nil && m.Vev.Enabled,
				"thim":                 m.Thim != nil && m.Thim.Enabled,
				"riss":                 m.Riss != nil && m.Riss.Enabled,
			}
		}
		printJSON(map[string]any{
			"workspace": proj.Name,
			"kotlin":    proj.Kotlin,
			"jvm":       proj.JVM,
			"modules":   nodes,
		})
		return 0
	}

	fmt.Printf("%s (kotlin=%s, jvm=%s, modules=%d)\n", proj.Name, proj.Kotlin, proj.JVM, len(proj.ModuleOrder))
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		if len(m.ProjectDeps) > 0 {
			fmt.Printf("  :%s -> %s\n", id, strings.Join(m.ProjectDeps, ", "))
		} else {
			fmt.Printf("  :%s\n", id)
		}
	}
	return 0
}

func cmdAffected(args []string) int {
	args = reorderFlags(args, map[string]bool{"base": true})
	fs := flag.NewFlagSet("affected", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	baseRef := fs.String("base", "HEAD", "git base ref")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}
	changed, err := gitChangedFiles(proj.RootDir, *baseRef)
	if err != nil {
		return fail(*jsonOut, err)
	}
	affected := graph.AffectedModules(proj, changed)
	if *jsonOut {
		printJSON(map[string]any{
			"base":          *baseRef,
			"changed_files": changed,
			"affected":      affected,
		})
		return 0
	}
	for _, id := range affected {
		fmt.Println(id)
	}
	return 0
}

func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	kotlinVer := fs.String("kotlin", config.DefaultKotlinVersion, "Kotlin version")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(false, err)
	}
	tomlPath := filepath.Join(cwd, "smie.toml")
	if _, err := os.Stat(tomlPath); err == nil {
		return fail(false, fmt.Errorf("smie.toml already exists"))
	}
	content := fmt.Sprintf(`[workspace]
name = %q
kotlin = %q

[dependencies]
junit-jupiter = "org.junit.jupiter:junit-jupiter:5.12.2"
`, filepath.Base(cwd), *kotlinVer)
	if err := os.WriteFile(tomlPath, []byte(content), 0o644); err != nil {
		return fail(false, err)
	}
	fmt.Printf("Created %s\n", tomlPath)
	return 0
}

func cmdImportGradle(args []string) int {
	args = reorderFlags(args, map[string]bool{})
	fs := flag.NewFlagSet("import-gradle", flag.ContinueOnError)
	force := fs.Bool("force", false, "overwrite existing smie.toml files")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dir := "."
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	}
	count, err := importer.ImportGradle(dir, *force)
	if err != nil {
		return fail(false, err)
	}
	fmt.Printf("Generated %d smie.toml file(s)\n", count)
	return 0
}

func cmdClean(args []string) int {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	all := fs.Bool("all", false, "also clear global ~/.smie/cache")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root, err := config.FindRoot(".")
	if err == nil {
		_ = os.RemoveAll(filepath.Join(root, ".smie"))
		fmt.Printf("Cleaned %s\n", filepath.Join(root, ".smie"))
	}
	if *all {
		cdir := filepath.Join(maven.SmieHome(), "cache")
		_ = os.RemoveAll(cdir)
		fmt.Printf("Cleaned %s\n", cdir)
	}
	return 0
}

func cmdWorker(args []string) int {
	if len(args) > 0 && args[0] == "status" {
		kotlinVer := config.DefaultKotlinVersion
		if proj, err := loadProject(); err == nil {
			kotlinVer = proj.Kotlin
		}
		if st, sock, running := worker.QuerySocketStatus(kotlinVer); running {
			st["socket"] = sock
			st["kotlin"] = kotlinVer
			printJSON(st)
		} else {
			fmt.Printf("No running Smie worker for kotlin=%s (%s)\n", kotlinVer, sock)
		}
		return 0
	}
	if len(args) > 0 && args[0] == "stop" {
		if proj, err := loadProject(); err == nil {
			worker.StopSocketWorker(proj.Kotlin)
		}
		matches, _ := filepath.Glob(fmt.Sprintf("/tmp/smie-%d-*.sock", os.Getuid()))
		for _, m := range matches {
			_ = os.Remove(m)
		}
		fmt.Println("Stopped shared Smie worker(s).")
		return 0
	}
	fmt.Println("Usage: smie worker [status | stop]")
	return 0
}

func cmdPg(args []string) int {
	if len(args) > 0 && args[0] == "stop" {
		if err := pgcluster.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		fmt.Println("Stopped shared PostgreSQL 19 build cluster.")
		return 0
	}
	fmt.Println("Usage: smie pg stop")
	return 0
}

func loadProject() (*config.Project, error) {
	root, err := config.FindRoot(".")
	if err != nil {
		return nil, err
	}
	return config.Load(root)
}

func gitChangedFiles(rootDir, baseRef string) ([]string, error) {
	cmd := exec.Command("git", "diff", "--name-only", baseRef)
	cmd.Dir = rootDir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, line)
		}
	}
	uCmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
	uCmd.Dir = rootDir
	if uOut, err := uCmd.Output(); err == nil {
		for _, line := range strings.Split(string(uOut), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				files = append(files, line)
			}
		}
	}
	return files, nil
}

func fail(jsonOut bool, err error) int {
	if jsonOut {
		printJSON(map[string]any{"ok": false, "error": err.Error()})
	} else {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
	}
	return 1
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
