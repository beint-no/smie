package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/beint-no/smie/internal/analyzer"
	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/checks"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/ide"
	"github.com/beint-no/smie/internal/importer"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/publish"
	"github.com/beint-no/smie/internal/runner"
	"github.com/beint-no/smie/internal/worker"
)

// Version is set by the release build, which also sets released.
var (
	Version  = "2.4.2"
	released = ""
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func Run(args []string) int {
	keepFilesFromChildren()
	maven.ClientName = "smie/" + Version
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
	case "analyze", "a":
		return cmdAnalyze(rest)
	case "test", "t":
		return cmdTest(rest)
	case "run", "r":
		return cmdRun(rest)
	case "lock":
		return cmdLock(rest)
	case "compact":
		return cmdCompact(rest)
	case "explain":
		return cmdExplain(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "cache":
		return cmdCache(rest)
	case "publish":
		return cmdPublish("publish", rest)
	case "bundle":
		return cmdPublish("bundle", rest)
	case "graph":
		return cmdGraph(rest)
	case "affected":
		return cmdAffected(rest)
	case "init":
		return cmdInit(rest)
	case "idea":
		return cmdIdea(rest)
	case "outdated":
		return cmdOutdated(rest)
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
	fmt.Print(`smie - build tool for Kotlin and Java on JDK 27

Usage:
  smie <command> [options] [modules...]

Build:
  build, b        Compile modules and package JARs
  dist            Build the application as layers for a container image (.smie/dist/<module>/)
  boot-jar        Build one executable Spring Boot JAR
  run, r          Build and start an application with its [dev] settings (--main CLASS for another main class)
  dev-launch      Write the files another tool can start the application from (.smie/dev-launch/<module>/)

Verify:
  check, c        Build, then run every check and every test. Takes no modules
  analyze, a      Run native bytecode & Kotlin static analysis (--rank, --json, --diff, --gradle)
  test, t         Run JUnit tests. Results are reused until something they depend on changes
  explain         Say why a module was rebuilt or taken from the cache
  affected        List modules affected by uncommitted and unmerged changes
  graph           Print the module graph

Dependencies:
  lock            Update smie.lock after changing dependencies (--refresh resolves everything again)
  outdated        List newer versions of what smie.toml names
  bundle          Check everything and pack the [publish] modules as a Maven repository (.smie/bundle/)
  publish         Do the same, then sign and release on Maven Central (--local installs in ~/.m2 instead)

Database:
  compact         Fold the Pgway migrations of a module into one V1, once all of them are applied in production
  pg stop         Stop the shared PostgreSQL used by checks

Setup:
  init            Create smie.toml
  idea            Write IntelliJ IDEA project files. Run it again after changing smie.toml
  import-gradle   Create smie.toml files from a Gradle build and list what could not be converted
  doctor          Check JDK 27, PostgreSQL 19, the worker, the cache and smie.lock
  cache           Show or shrink the shared cache (stats | gc)
  worker          Show or stop the shared compiler process (status | stop)
  clean           Delete .smie/
  version         Print the version

Options:
  --json               Machine-readable output
  -j, --jobs N         Parallel jobs (default: number of CPUs)
  --affected           Only modules affected by git changes (build and test)
  --locked             Fail when smie.lock is out of date instead of updating it. Use it in CI and deployments
  --no-cache           Rebuild everything
  --override G=PATH    Use a local checkout of a library (repeatable)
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

func cmdCompact(args []string) int {
	o := newOptions("compact")
	if !o.parse(args) {
		return 2
	}
	proj, _, unlock, err := o.open()
	if err != nil {
		return fail(*o.json, err)
	}
	defer unlock()
	id := o.fs.Arg(0)
	if id == "" {
		var found []string
		for _, name := range proj.ModuleOrder {
			if m := proj.Modules[name]; m.Pgway != nil && m.Pgway.Enabled {
				found = append(found, name)
			}
		}
		if len(found) != 1 {
			return fail(*o.json, fmt.Errorf("name one module with [pgway]: %s", strings.Join(found, ", ")))
		}
		id = found[0]
	}
	m := proj.Modules[strings.TrimPrefix(id, ":")]
	if m == nil {
		return fail(*o.json, fmt.Errorf("unknown module %s", id))
	}
	deps, err := maven.ResolveWorkspace(proj.RootDir, graph.WorkspaceRequest(proj), proj.Repositories, lockMode(*o.refresh, *o.locked))
	if err != nil {
		return fail(*o.json, err)
	}
	report, err := checks.CompactMigrations(proj, m, deps)
	if err != nil {
		return fail(*o.json, err)
	}
	if *o.json {
		printJSON(map[string]any{"ok": true, "report": report})
	} else {
		fmt.Print(report)
	}
	return 0
}

func cmdOutdated(args []string) int {
	fs := flag.NewFlagSet("outdated", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}
	updates, err := maven.NewResolver(proj.Repositories).Outdated(graph.NamedVersions(proj))
	if err != nil {
		return fail(*jsonOut, err)
	}
	if *jsonOut {
		printJSON(map[string]any{"updates": updates})
		return 0
	}
	for _, u := range updates {
		fmt.Printf("%s %s -> %s\n", u.Module, u.Current, u.Latest)
	}
	if len(updates) == 0 {
		fmt.Println("Everything in smie.toml is up to date")
	}
	return 0
}

func cmdIdea(args []string) int {
	o := newOptions("idea")
	if !o.parse(args) {
		return 2
	}
	proj, _, unlock, err := o.open()
	if err != nil {
		return fail(*o.json, err)
	}
	defer unlock()
	build, err := graph.Build(proj, graph.BuildOptions{Jobs: *o.jobs, NoCache: *o.noCache, Lock: lockMode(*o.refresh, *o.locked)})
	if err != nil {
		return fail(*o.json, err)
	}
	if !build.OK {
		printBuild(build)
		return 1
	}
	if err := ide.WriteIdea(proj, build); err != nil {
		return fail(*o.json, err)
	}
	fmt.Printf("Wrote %s for %d modules\n", filepath.Join(proj.RootDir, ".idea"), len(proj.ModuleOrder))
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

// options are the flags build, check and test share.
type options struct {
	fs        *flag.FlagSet
	json      *bool
	jobs      *int
	noCache   *bool
	noDaemon  *bool
	refresh   *bool
	locked    *bool
	affected  *bool
	base      *string
	overrides stringSliceFlag
}

func newOptions(name string) *options {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	o := &options{fs: fs}
	o.json = fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	o.jobs = fs.Int("jobs", defaultJobs(), "parallel jobs")
	fs.IntVar(o.jobs, "j", defaultJobs(), "parallel jobs")
	o.noCache = fs.Bool("no-cache", false, "do not use earlier results")
	o.noDaemon = fs.Bool("no-daemon", false, "use a compiler process of its own")
	o.refresh = fs.Bool("refresh", false, "resolve dependencies again")
	o.locked = fs.Bool("locked", false, "fail if smie.lock is out of date")
	fs.Var(&o.overrides, "override", "local override group=../path")
	return o
}

func (o *options) withAffected() *options {
	o.affected = o.fs.Bool("affected", false, "only modules affected by git changes")
	o.base = o.fs.String("base", "HEAD", "git ref --affected compares with")
	return o
}

func (o *options) parse(args []string) bool {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "base": true, "override": true, "filter": true, "main": true})
	if o.fs.Parse(args) != nil {
		return false
	}
	if *o.noDaemon {
		os.Setenv("SMIE_NO_DAEMON", "1")
	}
	return true
}

// open loads the workspace and takes its lock. targets is nil when --affected finds nothing to do.
func (o *options) open() (proj *config.Project, targets []string, unlock func(), err error) {
	proj, unlock, err = openWorkspace()
	if err != nil {
		return nil, nil, nil, err
	}
	if err := applyOverrideFlags(proj, o.overrides); err != nil {
		return nil, nil, nil, err
	}
	targets = append([]string{}, o.fs.Args()...)
	if o.affected != nil && *o.affected {
		changed, err := gitChangedFiles(proj.RootDir, *o.base)
		if err != nil {
			return nil, nil, nil, err
		}
		if targets = graph.AffectedModules(proj, changed); len(targets) == 0 {
			targets = nil
		}
	}
	return proj, targets, unlock, nil
}

// openWorkspace prepares for a command that builds.
func openWorkspace() (*config.Project, func(), error) {
	proj, err := loadProject()
	if err != nil {
		return nil, nil, err
	}
	jdk, err := worker.FindJDK()
	if err != nil {
		return nil, nil, err
	}
	cache.Engine = strings.Join([]string{Version, buildID(), worker.CodeID(), jdk.ID}, "/")
	unlock, err := graph.LockWorktree(proj.RootDir)
	return proj, unlock, err
}

// buildID tells development builds of Smie apart. A release is identified by its version.
func buildID() string {
	if released == "true" {
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	info, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("dev-%d-%d", info.Size(), info.ModTime().UnixNano())
}

func nothingAffected(jsonOut bool) int {
	if jsonOut {
		printJSON(map[string]any{"ok": true, "affected": []string{}})
	} else {
		fmt.Println("No affected modules.")
	}
	return 0
}

func printDiagnostics(diags []worker.Diagnostic) {
	for _, d := range diags {
		if d.Severity != "error" && d.Severity != "warning" {
			continue
		}
		if d.File != "" {
			fmt.Fprintf(os.Stderr, "  %s:%d:%d: ", d.File, d.Line, d.Col)
		} else {
			fmt.Fprint(os.Stderr, "  ")
		}
		fmt.Fprintf(os.Stderr, "%s: %s\n", d.Severity, d.Message)
	}
}

func printBuild(res *graph.BuildResult) {
	for _, id := range res.ModuleOrder {
		mr := res.Modules[id]
		if mr.Status == "failed" {
			fmt.Fprintf(os.Stderr, "FAIL %s (%dms)\n", id, mr.DurationMs)
			if mr.Error != "" {
				fmt.Fprintf(os.Stderr, "  %s\n", mr.Error)
			}
		} else if len(mr.Diagnostics) > 0 {
			fmt.Fprintf(os.Stderr, "WARN %s\n", id)
		}
		printDiagnostics(mr.Diagnostics)
	}
}

func printTests(suite *runner.TestSuiteResult) {
	if suite.Build != nil {
		printBuild(suite.Build)
	}
	for _, mr := range suite.Modules {
		if mr.Status == "failed" && mr.Error != "" {
			fmt.Fprintf(os.Stderr, "FAIL [%s]: %s\n", mr.Module, mr.Error)
			printDiagnostics(mr.Diagnostics)
		}
		for _, f := range mr.Failures {
			fmt.Fprintf(os.Stderr, "FAIL [%s] %s.%s: %s\n", f.Module, f.ClassName, f.TestName, f.Message)
			if f.StackTrace != "" {
				fmt.Fprintf(os.Stderr, "%s\n", f.StackTrace)
			}
		}
		if len(mr.Failures) > 0 {
			fmt.Fprintf(os.Stderr, "  output: %s\n", mr.OutputFile)
		}
	}
}

func status(ok bool) (string, int) {
	if ok {
		return "OK", 0
	}
	return "FAILED", 1
}

func cmdBuild(args []string, forceBoot, forceDist, forceDevLaunch bool) int {
	o := newOptions("build").withAffected()
	boot := o.fs.Bool("boot", forceBoot, "package Spring Boot JARs")
	dist := o.fs.Bool("dist", forceDist, "assemble layered distributions")
	devLaunch := o.fs.Bool("dev-launch", forceDevLaunch, "write dev-launch metadata")
	if !o.parse(args) {
		return 2
	}
	proj, targets, unlock, err := o.open()
	if err != nil {
		return fail(*o.json, err)
	}
	defer unlock()
	if targets == nil {
		return nothingAffected(*o.json)
	}
	res, err := graph.Build(proj, graph.BuildOptions{
		Targets: targets, Jobs: *o.jobs, NoCache: *o.noCache, Lock: lockMode(*o.refresh, *o.locked),
		PackageBoot: *boot, PackageDist: *dist, WriteDevLaunch: *devLaunch,
	})
	if err != nil {
		return fail(*o.json, err)
	}
	defer cache.NewStore().AutoGC()
	word, code := status(res.OK)
	if *o.json {
		printJSON(res)
		return code
	}
	printBuild(res)
	for _, id := range res.ModuleOrder {
		mr := res.Modules[id]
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
	fmt.Printf("smie build %s in %dms (resolve: %dms, built: %d, cached: %d, failed: %d, skipped: %d)\n",
		word, res.DurationMs, res.ResolveMs, res.Built, res.Cached, res.Failed, res.Skipped)
	return code
}

// cmdCheck is the gate before a merge: it builds everything, runs every check and every test. It always covers the
// whole workspace, because checks such as "this table is unused" have no answer for a part of it.
func cmdCheck(args []string) int {
	o := newOptions("check")
	if !o.parse(args) {
		return 2
	}
	if o.fs.NArg() > 0 {
		return fail(*o.json, fmt.Errorf("smie check covers the whole workspace and takes no modules; use smie build or smie test for %s", strings.Join(o.fs.Args(), " ")))
	}
	proj, _, unlock, err := o.open()
	if err != nil {
		return fail(*o.json, err)
	}
	defer unlock()
	_, code := checkWorkspace(o, proj, false)
	return code
}

// checkWorkspace builds everything, runs every check and test, and prints the outcome.
func checkWorkspace(o *options, proj *config.Project, scratch bool) (*graph.BuildResult, int) {
	start := time.Now()
	build, err := graph.Build(proj, graph.BuildOptions{
		Jobs: *o.jobs, NoCache: *o.noCache, Lock: lockMode(*o.refresh, *o.locked), IncludeTest: true, Scratch: scratch,
	})
	if err != nil {
		return nil, fail(*o.json, err)
	}
	defer cache.NewStore().AutoGC()
	if !build.OK {
		if *o.json {
			printJSON(map[string]any{"ok": false, "build": build})
		} else {
			printBuild(build)
			fmt.Printf("smie check FAILED in %dms (the build failed, so no checks or tests ran)\n", build.DurationMs)
		}
		return nil, 1
	}
	chk, err := checks.RunAll(proj, build, *o.jobs, *o.noCache)
	if err != nil {
		return nil, fail(*o.json, err)
	}
	suite, err := runner.RunTests(proj, runner.TestOptions{Jobs: *o.jobs, NoCache: *o.noCache, Build: build})
	if err != nil {
		return nil, fail(*o.json, err)
	}
	word, code := status(chk.OK && suite.OK)
	if *o.json {
		printJSON(map[string]any{"ok": code == 0, "checks": chk, "tests": suite})
		return build, code
	}
	printBuild(build)
	for _, r := range chk.Results {
		if r.Status == "failed" {
			fmt.Fprintf(os.Stderr, "FAIL %s [%s]: %s\n", r.Name, r.Module, r.Error)
		}
	}
	printTests(suite)
	fmt.Printf("smie check %s in %dms (build: %dms, checks: %d passed, %d failed, tests: %d passed, %d failed, %d skipped)\n",
		word, time.Since(start).Milliseconds(), build.DurationMs, chk.Passed, chk.Failed, suite.Passed, suite.Failed, suite.Skipped)
	return build, code
}

func cmdAnalyze(args []string) int {
	args = reorderFlags(args, map[string]bool{
		"j": true, "jobs": true,
		"out": true, "diff": true,
		"module": true, "subdir": true,
		"rule": true, "exclude-rule": true,
		"fail-on": true, "classes": true,
	})
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "structured JSON output")
	rankOut := fs.Bool("rank", false, "ranked summary table by severity and rule ID")
	outFile := fs.String("out", "", "save full JSON report to file")
	diffFile := fs.String("diff", "", "multiset diff against previous JSON report (keyed by rule, file, symbol, message)")
	failOn := fs.String("fail-on", "none", "exit 1 on findings at or above severity: error|warning|info|none")
	forceGradle := fs.Bool("gradle", false, "force Gradle compiled classes discovery")
	noCache := fs.Bool("no-cache", false, "bypass CAS cache")
	noBuild := fs.Bool("no-build", false, "skip smie build on smie.toml workspaces")
	noDaemon := fs.Bool("no-daemon", false, "use a private worker JVM")
	listRules := fs.Bool("list-rules", false, "list all available static analysis rules")
	jobs := fs.Int("jobs", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "j", defaultJobs(), "parallel jobs")

	var modulesFlag, subdirsFlag, rulesFlag, excludeRulesFlag, classesFlag stringSliceFlag
	fs.Var(&modulesFlag, "module", "scope to module(s) (repeatable or comma-separated)")
	fs.Var(&subdirsFlag, "subdir", "scope to directory prefix(es) relative to workspace root (repeatable or comma-separated)")
	fs.Var(&rulesFlag, "rule", "run only listed rule(s) (repeatable or comma-separated)")
	fs.Var(&excludeRulesFlag, "exclude-rule", "exclude listed rule(s) (repeatable or comma-separated)")
	fs.Var(&classesFlag, "classes", "explicit class directory or JAR to analyze (repeatable or comma-separated)")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *noDaemon {
		os.Setenv("SMIE_NO_DAEMON", "1")
	}

	if *listRules {
		if *jsonOut {
			printJSON(analyzer.AllRules)
			return 0
		}
		fmt.Printf("%-32s  %-8s  %-8s  %s\n", "RULE", "SEVERITY", "ENGINE", "DESCRIPTION")
		fmt.Printf("%-32s  %-8s  %-8s  %s\n", "--------------------------------", "--------", "--------", "-----------")
		for _, r := range analyzer.AllRules {
			fmt.Printf("%-32s  %-8s  %-8s  %s\n", r.ID, r.Severity, r.Engine, r.Description)
		}
		return 0
	}

	switch strings.ToLower(strings.TrimSpace(*failOn)) {
	case "", "none", "error", "warning", "info":
	default:
		return fail(*jsonOut, fmt.Errorf("invalid --fail-on value %q (expected error, warning, info, or none)", *failOn))
	}

	dir := "."
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	}

	// Set cache.Engine so smie.toml workspaces get sound CAS caching across versions
	if jdk, err := worker.FindJDK(); err == nil {
		cache.Engine = strings.Join([]string{Version, buildID(), worker.CodeID(), jdk.ID}, "/")
	}

	report, err := analyzer.Run(analyzer.Options{
		Dir:          dir,
		ForceGradle:  *forceGradle,
		ClassInputs:  expandCSVFlags(classesFlag),
		Modules:      expandCSVFlags(modulesFlag),
		Subdirs:      expandCSVFlags(subdirsFlag),
		Rules:        expandCSVFlags(rulesFlag),
		ExcludeRules: expandCSVFlags(excludeRulesFlag),
		Jobs:         *jobs,
		NoCache:      *noCache,
		NoBuild:      *noBuild,
		FailOn:       *failOn,
	})
	if err != nil {
		return fail(*jsonOut, err)
	}

	if *outFile != "" {
		if err := writeReportJSON(*outFile, report); err != nil {
			return fail(*jsonOut, err)
		}
	}

	if *diffFile != "" {
		raw, err := os.ReadFile(*diffFile)
		if err != nil {
			return fail(*jsonOut, fmt.Errorf("read --diff baseline %s: %w", *diffFile, err))
		}
		var prev analyzer.Report
		if err := json.Unmarshal(raw, &prev); err != nil {
			return fail(*jsonOut, fmt.Errorf("parse --diff baseline %s: %w", *diffFile, err))
		}
		diff := analyzer.ComputeDiff(&prev, report)
		ok := !analyzer.ShouldFail(diff.Added, *failOn)
		if *jsonOut {
			printJSON(map[string]any{
				"ok":   ok,
				"diff": diff,
				"current": map[string]any{
					"duration_ms":           report.DurationMs,
					"classes_analyzed":      report.ClassesAnalyzed,
					"kotlin_files_analyzed": report.KotlinFilesAnalyzed,
					"counts":                report.Counts,
				},
			})
		} else {
			fmt.Print(analyzer.FormatDiff(diff, report))
		}
		if !ok {
			return 1
		}
		return 0
	}

	if *jsonOut {
		printJSON(report)
	} else if *rankOut {
		fmt.Print(analyzer.FormatRank(report))
	} else {
		fmt.Print(analyzer.FormatHuman(report))
	}

	if !report.OK {
		return 1
	}
	return 0
}

func expandCSVFlags(raw []string) []string {
	var out []string
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func writeReportJSON(path string, report *analyzer.Report) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func cmdTest(args []string) int {
	o := newOptions("test").withAffected()
	filter := o.fs.String("filter", "", "regular expression for test class names")
	mainClass := o.fs.String("main", "", "run this main class from the test sources; its arguments follow --")
	var mainArgs []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, mainArgs = args[:i], args[i+1:]
	}
	if !o.parse(args) {
		return 2
	}
	if *mainClass != "" && o.fs.NArg() != 1 {
		return fail(*o.json, errors.New("--main needs exactly one module"))
	}
	proj, targets, unlock, err := o.open()
	if err != nil {
		return fail(*o.json, err)
	}
	defer unlock()
	if targets == nil {
		return nothingAffected(*o.json)
	}
	suite, err := runner.RunTests(proj, runner.TestOptions{
		Targets: targets, Filter: *filter, Main: *mainClass, Args: mainArgs, Jobs: *o.jobs, NoCache: *o.noCache, Lock: lockMode(*o.refresh, *o.locked),
	})
	if err != nil {
		return fail(*o.json, err)
	}
	if *filter != "" && suite.OK && suite.Passed+suite.Skipped == 0 {
		return fail(*o.json, fmt.Errorf("no test class matches %q", *filter))
	}
	word, code := status(suite.OK)
	if *mainClass != "" && suite.OK {
		return 0
	}
	if *o.json {
		printJSON(suite)
		return code
	}
	printTests(suite)
	fmt.Printf("smie test %s in %dms (passed: %d, failed: %d, skipped: %d, cached modules: %d)\n",
		word, suite.DurationMs, suite.Passed, suite.Failed, suite.Skipped, suite.Cached)
	return code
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

	// 1. JDK
	if jdk, err := worker.FindJDK(); err != nil {
		add("jdk", false, err.Error())
	} else {
		add("jdk", true, fmt.Sprintf("%s (%s)", jdk.Version, jdk.Home))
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
	if proj, err := loadProject(); err == nil {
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
	running := worker.Running()
	for _, w := range running {
		add("worker", true, fmt.Sprintf("pid %d, heap %d of %d MB, %d requests", w.PID, w.HeapUsedMB, w.HeapMaxMB, w.Requests))
	}
	if len(running) == 0 {
		add("worker", true, "not running, starts when needed")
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

// cmdPublish covers publish and bundle. Both check the whole workspace first, because a release cannot be replaced.
func cmdPublish(command string, args []string) int {
	o := newOptions(command)
	local := false
	if command == "publish" {
		o.fs.BoolVar(&local, "local", false, "install in ~/.m2/repository instead, without checks")
	}
	if !o.parse(args) {
		return 2
	}
	if o.fs.NArg() > 0 {
		return fail(false, fmt.Errorf("the modules to publish are listed under [publish] in smie.toml"))
	}
	release := command == "publish" && !local
	var creds publish.Credentials
	var key *publish.Key
	if release {
		var err error
		if creds, err = publish.CredentialsFromEnv(); err != nil {
			return fail(false, err)
		}
		if key, err = publish.NewKey(creds.Key, creds.KeyPassword); err != nil {
			return fail(false, err)
		}
		defer key.Close()
	}
	proj, _, unlock, err := o.open()
	if err != nil {
		return fail(false, err)
	}
	defer unlock()
	if release {
		if err := releasable(proj); err != nil {
			return fail(false, err)
		}
	}
	var build *graph.BuildResult
	if local {
		if build, err = graph.Build(proj, graph.BuildOptions{Jobs: *o.jobs, NoCache: *o.noCache, Lock: lockMode(*o.refresh, *o.locked), Scratch: true}); err != nil {
			return fail(false, err)
		}
		if !build.OK {
			printBuild(build)
			return 1
		}
	} else if b, code := checkWorkspace(o, proj, true); code != 0 {
		return code
	} else {
		build = b
	}
	artifacts, err := publish.Artifacts(proj, build)
	if err != nil {
		return fail(false, err)
	}
	if local {
		if err := publish.Local(artifacts); err != nil {
			return fail(false, err)
		}
		for _, a := range artifacts {
			fmt.Printf("INSTALLED %s\n", a.Coord)
		}
		return 0
	}
	name := proj.Name + "-" + proj.Version
	zip := filepath.Join(proj.RootDir, ".smie", "bundle", name+".zip")
	if err := publish.Bundle(artifacts, key, zip); err != nil {
		return fail(false, err)
	}
	for _, a := range artifacts {
		fmt.Printf("  %s\n", a.Coord)
	}
	fmt.Printf("BUNDLE %s\n", zip)
	if !release {
		return 0
	}
	if err := publish.Upload(zip, name, creds, func(s string) { fmt.Println("  " + s) }); err != nil {
		return fail(false, err)
	}
	fmt.Printf("PUBLISHED %s\n", name)
	return 0
}

// releasable makes sure that the released version can be found in Git again.
func releasable(proj *config.Project) error {
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", proj.RootDir}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	if strings.HasSuffix(proj.Version, "-SNAPSHOT") {
		return fmt.Errorf("%s is a snapshot", proj.Version)
	}
	if dirty, err := git("status", "--porcelain"); err != nil || dirty != "" {
		return errors.Join(errors.New("commit everything before publishing"), err)
	}
	tags, err := git("tag", "--points-at", "HEAD")
	if err != nil {
		return err
	}
	for _, tag := range strings.Fields(tags) {
		if strings.HasSuffix(tag, "v"+proj.Version) {
			return nil
		}
	}
	return fmt.Errorf("tag this commit v%s before publishing", proj.Version)
}

func cmdRun(args []string) int {
	var modID, mainClass string
	var extraArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			extraArgs = append(extraArgs, args[i+1:]...)
			break
		}
		if a == "--main" && i+1 < len(args) {
			i++
			mainClass = args[i]
		} else if modID == "" && !strings.HasPrefix(a, "-") {
			modID = a
		} else {
			extraArgs = append(extraArgs, a)
		}
	}
	proj, _, err := openWorkspace() // the lock ends when the application takes over the process
	if err != nil {
		return fail(false, err)
	}
	err = runner.RunMain(proj, modID, mainClass, extraArgs, defaultJobs())
	if failed, ok := errors.AsType[*runner.BuildFailed](err); ok {
		printBuild(failed.Result)
	}
	return fail(false, err)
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
junit-jupiter = "org.junit.jupiter:junit-jupiter:%s"
`, filepath.Base(cwd), *kotlinVer, config.DefaultJUnitVersion)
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
	count, skipped, err := importer.ImportGradle(dir, *force)
	if err != nil {
		return fail(false, err)
	}
	fmt.Printf("Generated %d smie.toml file(s)\n", count)
	if len(skipped) > 0 {
		fmt.Printf("\nNot converted (%d). Check that nothing here is needed before removing Gradle:\n", len(skipped))
		for _, s := range skipped {
			fmt.Println("  " + s)
		}
	}
	return 0
}

func cmdClean(args []string) int {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	all := fs.Bool("all", false, "also clear global ~/.smie/cache")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if root, err := config.FindRoot("."); err == nil {
		unlock, err := graph.LockWorktree(root)
		if err != nil {
			return fail(false, err)
		}
		defer unlock()
		if err := os.RemoveAll(filepath.Join(root, ".smie")); err != nil {
			return fail(false, err)
		}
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
	switch {
	case len(args) == 1 && args[0] == "status":
		running := worker.Running()
		if running == nil {
			running = []worker.Status{}
		}
		printJSON(running)
		return 0
	case len(args) == 1 && args[0] == "stop":
		fmt.Printf("Stopped %d worker(s).\n", worker.StopAll())
		return 0
	}
	fmt.Println("Usage: smie worker [status | stop]")
	return 2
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

// gitChangedFiles returns the absolute paths of files that differ from baseRef, untracked ones included. For a branch
// that is everything since it left baseRef. It looks at the whole repository: a workspace may be one directory of it.
func gitChangedFiles(rootDir, baseRef string) ([]string, error) {
	git := func(dir string, args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	top, err := git(rootDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	top = strings.TrimSpace(top)
	base, err := git(top, "merge-base", baseRef, "HEAD")
	if err != nil {
		return nil, err
	}
	changed, err := git(top, "diff", "--name-only", "--no-renames", "-z", strings.TrimSpace(base))
	if err != nil {
		return nil, err
	}
	untracked, err := git(top, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	// git resolves symbolic links in the path of the repository, so go back to the way the workspace is written.
	realRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		return nil, err
	}
	var files []string
	for name := range strings.SplitSeq(changed+untracked, "\x00") {
		if name == "" {
			continue
		}
		abs := filepath.Join(top, name)
		if rel, err := filepath.Rel(realRoot, abs); err == nil {
			abs = filepath.Join(rootDir, rel)
		}
		files = append(files, abs)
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
