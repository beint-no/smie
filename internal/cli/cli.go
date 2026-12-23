package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/beint-no/smie/internal/checks"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/importer"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/runner"
	"github.com/beint-no/smie/internal/worker"
)

var Version = "1.0.0"

func Run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "build", "b":
		return cmdBuild(rest, false, false)
	case "dist":
		return cmdBuild(rest, false, true)
	case "boot-jar", "package":
		return cmdBuild(rest, true, false)
	case "check", "c":
		return cmdCheck(rest)
	case "test", "t":
		return cmdTest(rest)
	case "run", "r":
		return cmdRun(rest)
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
  dist            Build and assemble fast layered distribution (Docker/jlink-ready, ~30ms)
  boot-jar        Build modules and package executable Spring Boot BootJar(s)
  check, c        Build and run verification checks (Vev, Pgway, conventions, image resources)
  test, t         Compile and run JUnit 5 tests (cached per module)
  run, r          Build and run a module's main class
  graph           Print the module dependency graph
  affected        List modules affected by git changes
  init            Create a new smie.toml in the current directory
  import-gradle   Convert Gradle build files (reai, eteo, libraries) to smie.toml
  clean           Remove build outputs (.smie/)
  worker stop     Stop the shared stateless compiler worker
  pg stop         Stop the shared PostgreSQL 19 build cluster
  version         Print smie version

Common flags (may appear before or after targets):
  --json          Emit structured JSON output (agent-friendly)
  -j, --jobs N    Parallelism (default: CPU count, max 12)
  --boot          Package Spring Boot executable JAR(s)
  --no-cache      Bypass local APFS/CAS build cache
  --no-daemon     Use ephemeral compiler JVM instead of shared stateless worker
  --refresh       Refresh Maven dependencies and smie.lock
  --affected      Only build/test modules affected by git changes
`)
}

func defaultJobs() int {
	n := runtime.NumCPU()
	if n < 2 {
		return 2
	}
	return n
}

// reorderFlags moves flags before positional args so `smie build web-app --json` works seamlessly.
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

func cmdBuild(args []string, forceBoot, forceDist bool) int {
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "base": true})
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "jobs", defaultJobs(), "parallel jobs")
	noCache := fs.Bool("no-cache", false, "bypass build cache")
	noDaemon := fs.Bool("no-daemon", false, "disable shared stateless compiler worker")
	refresh := fs.Bool("refresh", false, "refresh smie.lock")
	boot := fs.Bool("boot", forceBoot, "package Spring Boot BootJar")
	dist := fs.Bool("dist", forceDist, "assemble layered distribution (Docker/jlink-ready)")
	affected := fs.Bool("affected", false, "only build git-affected modules")
	baseRef := fs.String("base", "HEAD", "git base ref for --affected")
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
		Targets:     targets,
		Jobs:        *jobs,
		NoCache:     *noCache,
		RefreshLock: *refresh,
		PackageBoot: *boot || forceBoot,
		PackageDist: *dist || forceDist,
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
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true})
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "jobs", defaultJobs(), "parallel jobs")
	noCache := fs.Bool("no-cache", false, "bypass build cache")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	proj, err := loadProject()
	if err != nil {
		return fail(*jsonOut, err)
	}

	buildRes, err := graph.Build(proj, graph.BuildOptions{
		Targets: fs.Args(),
		Jobs:    *jobs,
		NoCache: *noCache,
	})
	if err != nil {
		return fail(*jsonOut, err)
	}
	if !buildRes.OK {
		if *jsonOut {
			printJSON(buildRes)
		} else {
			fmt.Fprintf(os.Stderr, "build failed; skipping checks\n")
		}
		return 1
	}

	chkRes, err := checks.RunAll(proj, buildRes, *jobs)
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
	args = reorderFlags(args, map[string]bool{"j": true, "jobs": true, "filter": true, "base": true})
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	jsonOut := fs.Bool("json", os.Getenv("SMIE_FORMAT") == "json", "JSON output")
	jobs := fs.Int("j", defaultJobs(), "parallel jobs")
	fs.IntVar(jobs, "jobs", defaultJobs(), "parallel jobs")
	noCache := fs.Bool("no-cache", false, "bypass cache")
	noDaemon := fs.Bool("no-daemon", false, "disable shared stateless compiler worker")
	refresh := fs.Bool("refresh", false, "refresh smie.lock")
	filter := fs.String("filter", "", "test classname regex filter")
	affected := fs.Bool("affected", false, "only test git-affected modules")
	baseRef := fs.String("base", "HEAD", "git base ref for --affected")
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
		Targets:     targets,
		Filter:      *filter,
		Jobs:        *jobs,
		NoCache:     *noCache,
		RefreshLock: *refresh,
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
				"type":         m.Type,
				"project_deps": m.ProjectDeps,
				"maven_deps":   m.MavenDeps,
				"vev":          m.Vev != nil && m.Vev.Enabled,
				"thim":         m.Thim != nil && m.Thim.Enabled,
				"riss":         m.Riss != nil && m.Riss.Enabled,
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
	fmt.Println("Usage: smie worker stop")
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
