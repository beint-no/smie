// Package runner compiles and runs tests, and starts applications.
package runner

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

// A test JVM that runs longer than this is stuck.
const testTimeout = 30 * time.Minute

type TestOptions struct {
	Targets []string
	Filter  string
	Jobs    int
	NoCache bool
	Lock    maven.LockMode
	Build   *graph.BuildResult // a build of the targets including their test dependencies, when there is one already
}

type TestFailure struct {
	Module     string `json:"module"`
	ClassName  string `json:"class"`
	TestName   string `json:"test"`
	Message    string `json:"message"`
	StackTrace string `json:"stacktrace,omitempty"`
}

type ModuleTestResult struct {
	Module      string              `json:"module"`
	Status      string              `json:"status"` // "passed", "cached", "failed"
	Passed      int                 `json:"passed"`
	Failed      int                 `json:"failed"`
	Skipped     int                 `json:"skipped"`
	DurationMs  int64               `json:"duration_ms"`
	Failures    []TestFailure       `json:"failures,omitempty"`
	Diagnostics []worker.Diagnostic `json:"diagnostics,omitempty"`
	Error       string              `json:"error,omitempty"`
	OutputFile  string              `json:"output_file,omitempty"`
}

type TestSuiteResult struct {
	OK         bool                `json:"ok"`
	DurationMs int64               `json:"duration_ms"`
	BuildMs    int64               `json:"build_ms"`
	Passed     int                 `json:"passed"`
	Failed     int                 `json:"failed"`
	Skipped    int                 `json:"skipped"`
	Cached     int                 `json:"cached"`
	Modules    []*ModuleTestResult `json:"modules"`
	Failures   []TestFailure       `json:"failures,omitempty"`
	Build      *graph.BuildResult  `json:"build,omitempty"` // set when compilation failed
}

type testSummary struct {
	Passed  int `json:"passed"`
	Skipped int `json:"skipped"`
}

type testModule struct {
	*config.Module
	kotlin, java, resources []string
}

type suiteRun struct {
	proj     *config.Project
	opts     TestOptions
	build    *graph.BuildResult
	junit    []*maven.Artifact
	store    *cache.Store
	hashes   *cache.StatCache
	pool     *worker.Pool
	jdk      worker.JDK
	modulesM sync.Mutex
}

// RunTests compiles and runs the tests of the targets. A module whose inputs have passed before is not run again.
func RunTests(proj *config.Project, opts TestOptions) (*TestSuiteResult, error) {
	start := time.Now()
	opts.Jobs = max(opts.Jobs, 1)
	build := opts.Build
	if build == nil {
		var err error
		build, err = graph.Build(proj, graph.BuildOptions{
			Targets: opts.Targets, Jobs: opts.Jobs, Lock: opts.Lock, NoCache: opts.NoCache, IncludeTest: true,
		})
		if err != nil {
			return nil, err
		}
	}
	suite := &TestSuiteResult{OK: build.OK, BuildMs: build.DurationMs}
	defer func() { suite.DurationMs = time.Since(start).Milliseconds() }()
	if !build.OK {
		suite.Build = build
		return suite, nil
	}

	wanted := map[string]bool{}
	for _, t := range opts.Targets {
		wanted[strings.TrimPrefix(t, ":")] = true
	}
	var modules []testModule
	for _, id := range build.ModuleOrder {
		if len(wanted) > 0 && !wanted[id] {
			continue
		}
		tm := testModule{Module: proj.Modules[id]}
		var e1, e2, e3 error
		tm.kotlin, e1 = cache.CollectFiles(tm.Dir, tm.TestSrcDirs, []string{".kt"})
		tm.java, e2 = cache.CollectFiles(tm.Dir, tm.TestSrcDirs, []string{".java"})
		tm.resources, e3 = cache.CollectFiles(tm.Dir, tm.TestResourceDirs, nil)
		if err := errors.Join(e1, e2, e3); err != nil {
			return nil, err
		}
		if len(tm.kotlin)+len(tm.java) > 0 {
			modules = append(modules, tm)
		}
	}
	if len(modules) == 0 {
		return suite, nil
	}

	junit, err := build.Deps.ToolClasspath(graph.JUnitTool(proj)...)
	if err != nil {
		return nil, err
	}
	compilerCp, err := graph.CompilerClasspath(proj, build.Deps)
	if err != nil {
		return nil, err
	}
	jdk, err := worker.FindJDK()
	if err != nil {
		return nil, err
	}
	run := &suiteRun{
		proj: proj, opts: opts, build: build, junit: junit, jdk: jdk,
		store: cache.NewStore(), hashes: cache.LoadStatCache(proj.RootDir), pool: worker.NewPool(compilerCp, opts.Jobs),
	}
	defer run.hashes.Save()
	defer run.pool.Close()

	suite.Modules = make([]*ModuleTestResult, len(modules))
	sem := make(chan struct{}, opts.Jobs)
	var wg sync.WaitGroup
	for i, tm := range modules {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			res := &ModuleTestResult{Module: tm.ID}
			if err := run.module(tm, res); err != nil {
				res.Status, res.Error = "failed", err.Error()
			}
			res.DurationMs = time.Since(t0).Milliseconds()
			suite.Modules[i] = res
		})
	}
	wg.Wait()

	for _, m := range suite.Modules {
		suite.Passed += m.Passed
		suite.Failed += m.Failed
		suite.Skipped += m.Skipped
		suite.Failures = append(suite.Failures, m.Failures...)
		switch m.Status {
		case "cached":
			suite.Cached++
		case "failed":
			suite.OK = false
		}
	}
	return suite, nil
}

func (s *suiteRun) module(tm testModule, res *ModuleTestResult) error {
	// In "test" mode the keys of project dependencies cover their full content, not only what is visible to a
	// compiler, so an edit inside a method body runs the tests that may exercise it.
	jars, _, projectKey, mavenKey, err := graph.ComputeClasspath(s.proj, tm.Module, s.build.Modules, &s.modulesM, s.build.Deps, "test")
	if err != nil {
		return err
	}
	compiler, err := graph.ModuleCompilerInputs(s.proj, tm.Module, s.build.Deps)
	if err != nil {
		return err
	}
	files := append(append(append([]string{}, tm.kotlin...), tm.java...), tm.resources...)
	key, err := s.hashes.ComputeKeyFast(map[string]string{
		"step":         "test",
		"module":       tm.ID,
		"projects":     projectKey,
		"maven":        mavenKey,
		"junit":        s.junit[0].SHA256,
		"kotlin_args":  strings.Join(tm.KotlinArgs, "|"),
		"javac_args":   strings.Join(tm.JavacArgs, "|"),
		"plugins":      compiler.PluginKey,
		"processors":   compiler.ProcessorKey,
		"jvm_args":     strings.Join(tm.TestJVMArgs, "|"),
		"working_dir":  tm.TestWorkingDir,
		"test_classes": s.opts.Filter,
	}, tm.Dir, files)
	if err != nil {
		return err
	}
	if !s.opts.NoCache {
		if raw, hit := s.store.GetResult(key); hit {
			var sum testSummary
			if json.Unmarshal(raw, &sum) == nil {
				res.Status, res.Passed, res.Skipped = "cached", sum.Passed, sum.Skipped
				return nil
			}
		}
	}

	classes, err := graph.TempDir(s.proj, "test")
	if err != nil {
		return err
	}
	defer os.RemoveAll(classes)

	junitJar := s.junit[0].Path
	kotlinArgs := compiler.KotlinArgs
	if own := s.build.Modules[tm.ID]; own != nil && own.CachedJarPath != "" {
		kotlinArgs = append(append([]string{}, kotlinArgs...), "-Xfriend-paths="+own.CachedJarPath) // tests may use internal declarations
	}
	resp, err := s.pool.Compile(worker.CompileRequest{
		KtFiles:            tm.kotlin,
		JavaFiles:          tm.java,
		Classpath:          append(append([]string{}, jars...), junitJar),
		ProcessorClasspath: compiler.ProcessorCp,
		KotlinArgs:         kotlinArgs,
		JavacArgs:          tm.JavacArgs,
		OutDir:             classes,
		ModuleName:         graph.KotlinModuleName(s.proj, tm.Module) + "_test",
	})
	if err != nil {
		return err
	}
	res.Diagnostics = resp.Diagnostics
	if !resp.OK {
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		return errors.New("the tests do not compile")
	}
	for _, rd := range tm.TestResourceDirs {
		if err := copyDir(filepath.Join(tm.Dir, rd), classes); err != nil {
			return err
		}
	}

	reports := filepath.Join(s.proj.RootDir, ".smie", "test-reports", strings.ReplaceAll(tm.ID, ":", "__"))
	if err := errors.Join(os.RemoveAll(reports), os.MkdirAll(reports, 0o755)); err != nil {
		return err
	}
	// Everything is on the application class path, as in production and under Gradle. JUnit's launcher comes last, so
	// the versions the module itself asks for win.
	cp := append(append([]string{classes}, jars...), junitJar)
	args := []string{"-Xmx1g", "--enable-preview", "--enable-native-access=ALL-UNNAMED", "--illegal-native-access=deny"}
	args = append(args, tm.TestJVMArgs...)
	args = append(args,
		"-cp", strings.Join(cp, string(os.PathListSeparator)),
		"org.junit.platform.console.ConsoleLauncher", "execute",
		"--scan-class-path", classes,
		"--reports-dir", reports,
		"--details", "none", "--disable-banner", "--disable-ansi-colors",
	)
	if s.opts.Filter != "" {
		args = append(args, "--include-classname", s.opts.Filter)
	} else {
		args = append(args, "--include-classname", ".*") // the default only finds classes named *Test
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.jdk.Tool("java"), args...)
	cmd.Dir = tm.Dir
	if tm.TestWorkingDir == "root" {
		cmd.Dir = s.proj.RootDir
	}
	res.OutputFile = filepath.Join(reports, "output.txt")
	output, err := os.Create(res.OutputFile)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = output, output
	runErr := errors.Join(cmd.Run(), output.Close())

	if err := readReports(tm.ID, reports, res); err != nil {
		return err
	}
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("the tests did not finish within %s, see %s", testTimeout, res.OutputFile)
	case res.Failed > 0:
		res.Status = "failed"
		return nil
	case runErr != nil && s.opts.Filter != "" && res.Passed+res.Skipped == 0:
		res.Status = "passed" // no class in this module matches the filter
		return nil
	case runErr != nil:
		out, _ := os.ReadFile(res.OutputFile)
		return fmt.Errorf("%w\n%s", runErr, tail(string(out), 40))
	case res.Passed+res.Skipped == 0 && s.opts.Filter == "":
		return errors.New("there are test sources, but JUnit found no tests in them")
	}
	res.Status = "passed"
	if err := s.hashes.CheckUnchanged(files); err != nil {
		return err
	}
	if s.opts.NoCache {
		s.store.Drop(key)
	}
	raw, err := json.Marshal(testSummary{Passed: res.Passed, Skipped: res.Skipped})
	if err != nil {
		return err
	}
	return s.store.PutResult(key, raw)
}

func tail(s string, lines int) string {
	all := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(all[max(0, len(all)-lines):], "\n")
}

// RunMain builds a module and replaces this process with its main class, using the same class path, JVM arguments and
// environment as dev-launch. Signals and the exit code therefore belong to the application.
func RunMain(proj *config.Project, moduleID string, args []string, jobs int) error {
	moduleID = strings.TrimPrefix(moduleID, ":")
	if moduleID == "" {
		var runnable []string
		for _, id := range proj.ModuleOrder {
			if proj.Modules[id].Main != "" {
				runnable = append(runnable, id)
			}
		}
		if len(runnable) != 1 {
			return fmt.Errorf("name the module to run, one of: %s", strings.Join(runnable, ", "))
		}
		moduleID = runnable[0]
	}
	m, ok := proj.Modules[moduleID]
	if !ok {
		return fmt.Errorf("unknown module %q", moduleID)
	}
	if m.Main == "" {
		return fmt.Errorf("module %q has no main class in smie.toml", moduleID)
	}
	build, err := graph.Build(proj, graph.BuildOptions{Targets: []string{moduleID}, Jobs: jobs, WriteDevLaunch: true})
	if err != nil {
		return err
	}
	if !build.OK {
		return &BuildFailed{build}
	}
	return build.Modules[moduleID].Launch.Exec(args)
}

// BuildFailed carries the failed build, so the caller can print its diagnostics.
type BuildFailed struct{ Result *graph.BuildResult }

func (*BuildFailed) Error() string { return "build failed" }

type xmlTestSuite struct {
	Tests     int           `xml:"tests,attr"`
	Failures  int           `xml:"failures,attr"`
	Errors    int           `xml:"errors,attr"`
	Skipped   int           `xml:"skipped,attr"`
	TestCases []xmlTestCase `xml:"testcase"`
}

type xmlTestCase struct {
	Name      string      `xml:"name,attr"`
	ClassName string      `xml:"classname,attr"`
	Failure   *xmlFailure `xml:"failure"`
	Error     *xmlFailure `xml:"error"`
}

type xmlFailure struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

func readReports(module, dir string, res *ModuleTestResult) error {
	paths, err := filepath.Glob(filepath.Join(dir, "TEST-*.xml"))
	if err != nil {
		return err
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var ts xmlTestSuite
		if err := xml.Unmarshal(data, &ts); err != nil {
			return fmt.Errorf("read test report %s: %w", p, err)
		}
		failed := ts.Failures + ts.Errors
		res.Passed += ts.Tests - failed - ts.Skipped
		res.Failed += failed
		res.Skipped += ts.Skipped
		for _, tc := range ts.TestCases {
			f := tc.Failure
			if f == nil {
				f = tc.Error
			}
			if f != nil {
				res.Failures = append(res.Failures, TestFailure{
					Module: module, ClassName: tc.ClassName, TestName: tc.Name, Message: f.Message, StackTrace: strings.TrimSpace(f.Body),
				})
			}
		}
	}
	return nil
}

func copyDir(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(src, func(path string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return cache.Copy(path, filepath.Join(dst, rel))
	})
}
