package runner

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

type TestOptions struct {
	Targets     []string
	Filter      string
	Jobs        int
	NoCache     bool
	RefreshLock bool
}

type TestFailure struct {
	Module     string `json:"module"`
	ClassName  string `json:"class"`
	TestName   string `json:"test"`
	Message    string `json:"message"`
	StackTrace string `json:"stacktrace,omitempty"`
}

type ModuleTestResult struct {
	Module     string        `json:"module"`
	Status     string        `json:"status"` // "passed", "cached", "failed", "no-tests"
	Passed     int           `json:"passed"`
	Failed     int           `json:"failed"`
	Skipped    int           `json:"skipped"`
	DurationMs int64         `json:"duration_ms"`
	Failures   []TestFailure `json:"failures,omitempty"`
	Error      string        `json:"error,omitempty"`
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
}

type cachedTestSummary struct {
	Passed  int `json:"passed"`
	Skipped int `json:"skipped"`
}

func RunTests(proj *config.Project, opts TestOptions) (*TestSuiteResult, error) {
	start := time.Now()
	if opts.Jobs <= 0 {
		opts.Jobs = 4
	}

	// 1. Build main artifacts first
	buildRes, err := graph.Build(proj, graph.BuildOptions{
		Targets:     opts.Targets,
		Jobs:        opts.Jobs,
		RefreshLock: opts.RefreshLock,
		NoCache:     opts.NoCache,
		IncludeTest: true,
	})
	if err != nil {
		return nil, err
	}
	if !buildRes.OK {
		return &TestSuiteResult{
			OK:         false,
			DurationMs: time.Since(start).Milliseconds(),
			BuildMs:    buildRes.DurationMs,
		}, fmt.Errorf("build failed; aborting tests")
	}

	// 2. Find modules with test sources
	targetFilter := make(map[string]bool)
	for _, t := range opts.Targets {
		targetFilter[strings.TrimPrefix(t, ":")] = true
	}

	type testModInfo struct {
		mod       *config.Module
		ktFiles   []string
		javaFiles []string
		resFiles  []string
	}
	var toTest []testModInfo
	for _, id := range buildRes.ModuleOrder {
		if len(targetFilter) > 0 && !targetFilter[id] {
			continue
		}
		m := proj.Modules[id]
		kt, _ := cache.CollectFiles(m.Dir, m.TestSrcDirs, []string{".kt"})
		jv, _ := cache.CollectFiles(m.Dir, m.TestSrcDirs, []string{".java"})
		rs, _ := cache.CollectFiles(m.Dir, m.TestResourceDirs, nil)
		if len(kt) > 0 || len(jv) > 0 {
			toTest = append(toTest, testModInfo{mod: m, ktFiles: kt, javaFiles: jv, resFiles: rs})
		}
	}

	if len(toTest) == 0 {
		return &TestSuiteResult{
			OK:         true,
			DurationMs: time.Since(start).Milliseconds(),
			BuildMs:    buildRes.DurationMs,
		}, nil
	}

	// 3. Ensure junit-platform-console-standalone is available
	res := maven.NewResolver(proj.Repositories)
	junitCoord := maven.Coord{
		Group:    "org.junit.platform",
		Artifact: "junit-platform-console-standalone",
		Version:  proj.JUnit,
	}
	junitJar, junitHash, err := res.EnsureArtifact(junitCoord, "jar")
	if err != nil {
		return nil, fmt.Errorf("fetch junit-platform-console-standalone:%s: %w", proj.JUnit, err)
	}

	store := cache.NewStore()
	sc := cache.LoadStatCache(proj.RootDir)
	defer sc.Save()
	pool := worker.NewPool(proj.Kotlin, proj.Repositories, opts.Jobs)
	defer pool.Close()

	var mu sync.Mutex
	modResults := make([]*ModuleTestResult, len(toTest))
	sem := make(chan struct{}, opts.Jobs)
	var wg sync.WaitGroup

	for idx, item := range toTest {
		wg.Add(1)
		go func(i int, tm testModInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			mStart := time.Now()
			m := tm.mod
			// In "test" mode, ComputeClasspath returns FULL transitive runtime dependency cache keys
			// (NOT just ABI hashes!) so implementation-only edits in upstream dependencies soundly
			// invalidate and re-run downstream tests!
			cpJars, _, runtimeDepKeys, mavenHashes := graph.ComputeClasspath(
				proj, m, buildRes.Modules, &mu, buildRes.Artifacts, buildRes.Closures, "test",
			)

			// Wire Kotlin compiler plugins & javac annotation processors identically to main compilation
			ktArgs := append([]string{}, m.KotlinArgs...)
			for _, p := range m.Plugins {
				if coord, ok := graph.PluginArtifactCoord(p, proj.Kotlin); ok {
					if c, err := maven.ParseCoord(coord); err == nil {
						if art, ok := buildRes.Artifacts[c.GA()]; ok && art.Path != "" {
							ktArgs = append(ktArgs, "-Xplugin="+art.Path)
							mavenHashes[coord] = art.SHA256
							if strings.EqualFold(p, "spring") || strings.EqualFold(p, "kotlin-spring") {
								ktArgs = append(ktArgs, "-P", "plugin:org.jetbrains.kotlin.allopen:preset=spring")
							}
						}
					}
				}
			}

			var procCp []string
			var procHashParts []string
			seenProc := make(map[string]bool)
			for _, ap := range m.AnnotationProcessors {
				for _, ga := range buildRes.Closures[ap] {
					if art, ok := buildRes.Artifacts[ga]; ok && art.Path != "" && !seenProc[art.Path] {
						seenProc[art.Path] = true
						procCp = append(procCp, art.Path)
						procHashParts = append(procHashParts, ga+"="+art.SHA256)
					}
				}
			}
			sort.Strings(procCp)
			sort.Strings(procHashParts)

			mainRes := buildRes.Modules[m.ID]
			mainKey := ""
			if mainRes != nil {
				mainKey = mainRes.CacheKey
			}
			components := map[string]string{
				"v":               "2",
				"test_module":     m.ID,
				"main_key":        mainKey,
				"runtime_deps":    runtimeDepKeys,
				"junit":           junitHash,
				"kotlin_args":     strings.Join(ktArgs, "|"),
				"javac_args":      strings.Join(m.JavacArgs, "|"),
				"plugins":         strings.Join(m.Plugins, "|"),
				"ap_cp":           strings.Join(procHashParts, ";"),
				"test_jvm_args":   strings.Join(m.TestJVMArgs, "|"),
				"test_workdir":    m.TestWorkingDir,
				"filter":          opts.Filter,
			}
			for k, v := range mavenHashes {
				components["mvn:"+k] = v
			}

			allFiles := append([]string{}, tm.ktFiles...)
			allFiles = append(allFiles, tm.javaFiles...)
			allFiles = append(allFiles, tm.resFiles...)

			testKey, err := sc.ComputeKeyFast(components, m.Dir, allFiles)
			if err == nil && !opts.NoCache && opts.Filter == "" {
				if raw, hit := store.GetTestPass(testKey); hit {
					var cs cachedTestSummary
					_ = json.Unmarshal(raw, &cs)
					modResults[i] = &ModuleTestResult{
						Module:     m.ID,
						Status:     "cached",
						Passed:     cs.Passed,
						Skipped:    cs.Skipped,
						DurationMs: time.Since(mStart).Milliseconds(),
					}
					return
				}
			}

			// Compile test sources
			safeID := strings.ReplaceAll(m.ID, ":", "__")
			testClassesDir := filepath.Join(proj.RootDir, ".smie", "test-classes", safeID)
			_ = os.RemoveAll(testClassesDir)
			_ = os.MkdirAll(testClassesDir, 0o755)

			compileCp := append([]string{junitJar}, cpJars...)
			resp, err := pool.Compile(worker.CompileRequest{
				KtFiles:            tm.ktFiles,
				JavaFiles:          tm.javaFiles,
				Classpath:          compileCp,
				ProcessorClasspath: procCp,
				KotlinArgs:         ktArgs,
				JavacArgs:          m.JavacArgs,
				OutDir:             testClassesDir,
				ModuleName:         safeID + "_test",
			})
			if err != nil {
				modResults[i] = &ModuleTestResult{
					Module:     m.ID,
					Status:     "failed",
					Error:      err.Error(),
					DurationMs: time.Since(mStart).Milliseconds(),
				}
				return
			}
			if !resp.OK {
				var msgs []string
				for _, d := range resp.Diagnostics {
					msgs = append(msgs, fmt.Sprintf("%s:%d: %s", d.File, d.Line, d.Message))
				}
				errText := resp.Error
				if len(msgs) > 0 {
					errText = strings.Join(msgs, "\n")
				}
				modResults[i] = &ModuleTestResult{
					Module:     m.ID,
					Status:     "failed",
					Error:      errText,
					DurationMs: time.Since(mStart).Milliseconds(),
				}
				return
			}

			// Copy test resources into testClassesDir
			for _, rd := range m.TestResourceDirs {
				absRd := filepath.Join(m.Dir, rd)
				copyDirIfExists(absRd, testClassesDir)
			}

			// Execute JUnit Platform Console Standalone
			reportsDir := filepath.Join(proj.RootDir, ".smie", "test-reports", safeID)
			_ = os.RemoveAll(reportsDir)
			_ = os.MkdirAll(reportsDir, 0o755)

			runCp := append([]string{testClassesDir}, cpJars...)
			jArgs := []string{
				"-Xmx1g",
				"--enable-preview",
				"--enable-native-access=ALL-UNNAMED",
				"--illegal-native-access=deny",
			}
			jArgs = append(jArgs, m.TestJVMArgs...)
			jArgs = append(jArgs,
				"-jar", junitJar,
				"execute",
				"--class-path", strings.Join(runCp, string(os.PathListSeparator)),
				"--scan-class-path", testClassesDir,
				"--reports-dir", reportsDir,
				"--details", "none",
			)
			if opts.Filter != "" {
				jArgs = append(jArgs, "--include-classname", opts.Filter)
			}

			cmd := exec.Command(worker.FindJavaTool("java"), jArgs...)
			if m.TestWorkingDir == "root" {
				cmd.Dir = proj.RootDir
			} else {
				cmd.Dir = m.Dir
			}
			out, runErr := cmd.CombinedOutput()

			passed, failed, skipped, failures := parseJUnitReports(m.ID, reportsDir)
			status := "passed"
			errMsg := ""
			if runErr != nil || failed > 0 {
				status = "failed"
				if failed == 0 && runErr != nil {
					errMsg = fmt.Sprintf("%v\n%s", runErr, string(out))
				}
			} else if testKey != "" && opts.Filter == "" {
				raw, _ := json.Marshal(cachedTestSummary{Passed: passed, Skipped: skipped})
				_ = store.PutTestPass(testKey, raw)
			}

			modResults[i] = &ModuleTestResult{
				Module:     m.ID,
				Status:     status,
				Passed:     passed,
				Failed:     failed,
				Skipped:    skipped,
				DurationMs: time.Since(mStart).Milliseconds(),
				Failures:   failures,
				Error:      errMsg,
			}
		}(idx, item)
	}
	wg.Wait()

	suite := &TestSuiteResult{
		OK:         true,
		DurationMs: time.Since(start).Milliseconds(),
		BuildMs:    buildRes.DurationMs,
		Modules:    modResults,
	}
	for _, mr := range modResults {
		suite.Passed += mr.Passed
		suite.Failed += mr.Failed
		suite.Skipped += mr.Skipped
		if mr.Status == "cached" {
			suite.Cached++
		}
		if mr.Status == "failed" {
			suite.OK = false
		}
		suite.Failures = append(suite.Failures, mr.Failures...)
	}
	return suite, nil
}

// RunMain builds the target module and executes its Main class.
func RunMain(proj *config.Project, moduleID string, extraArgs []string) error {
	moduleID = strings.TrimPrefix(moduleID, ":")
	if moduleID == "" {
		if len(proj.ModuleOrder) == 1 {
			moduleID = proj.ModuleOrder[0]
		} else {
			for _, id := range proj.ModuleOrder {
				if proj.Modules[id].Main != "" {
					moduleID = id
					break
				}
			}
		}
	}
	m, ok := proj.Modules[moduleID]
	if !ok {
		return fmt.Errorf("unknown module %q", moduleID)
	}
	if m.Main == "" {
		return fmt.Errorf("module %q has no 'main' class configured in smie.toml", moduleID)
	}

	buildRes, err := graph.Build(proj, graph.BuildOptions{
		Targets: []string{moduleID},
		Jobs:    4,
	})
	if err != nil {
		return err
	}
	if !buildRes.OK {
		return fmt.Errorf("build failed")
	}

	var mu sync.Mutex
	cpJars, _, _, _ := graph.ComputeClasspath(proj, m, buildRes.Modules, &mu, buildRes.Artifacts, buildRes.Closures, "runtime")
	if res := buildRes.Modules[moduleID]; res != nil && res.JarPath != "" {
		cpJars = append([]string{res.JarPath}, cpJars...)
	}

	// Deduplicate classpath
	seen := make(map[string]bool)
	var cleanCp []string
	for _, j := range cpJars {
		if !seen[j] {
			seen[j] = true
			cleanCp = append(cleanCp, j)
		}
	}
	if len(cleanCp) > 1 {
		sort.Strings(cleanCp[1:])
	}

	args := append([]string{"--enable-preview", "--enable-native-access=ALL-UNNAMED", "-cp", strings.Join(cleanCp, string(os.PathListSeparator)), m.Main}, extraArgs...)
	cmd := exec.Command(worker.FindJavaTool("java"), args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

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

func parseJUnitReports(modID, dir string) (passed, failed, skipped int, failures []TestFailure) {
	matches, _ := filepath.Glob(filepath.Join(dir, "TEST-*.xml"))
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var ts xmlTestSuite
		if err := xml.Unmarshal(data, &ts); err != nil {
			continue
		}
		f := ts.Failures + ts.Errors
		pCount := ts.Tests - f - ts.Skipped
		if pCount < 0 {
			pCount = 0
		}
		passed += pCount
		failed += f
		skipped += ts.Skipped

		for _, tc := range ts.TestCases {
			fail := tc.Failure
			if fail == nil {
				fail = tc.Error
			}
			if fail != nil {
				failures = append(failures, TestFailure{
					Module:     modID,
					ClassName:  tc.ClassName,
					TestName:   tc.Name,
					Message:    fail.Message,
					StackTrace: strings.TrimSpace(fail.Body),
				})
			}
		}
	}
	return passed, failed, skipped, failures
}

func copyDirIfExists(src, dst string) {
	info, err := os.Stat(src)
	if err != nil || !info.IsDir() {
		return
	}
	_ = filepath.WalkDir(src, func(path string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		_ = os.MkdirAll(filepath.Dir(target), 0o755)
		b, err := os.ReadFile(path)
		if err == nil {
			_ = os.WriteFile(target, b, 0o644)
		}
		return nil
	})
}
