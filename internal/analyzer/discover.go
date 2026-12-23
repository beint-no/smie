package analyzer

import (
	"archive/zip"
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
)

// ModuleTarget describes one discovered module's bytecode and source inputs.
type ModuleTarget struct {
	ID               string
	Dir              string
	RelDir           string
	ClassInputs      []string
	SourceDirs       []string
	GeneratedSources []string
	CacheKey         string // populated for smie.toml builds
}

// WorkspaceTarget is the full analysis target discovered from smie.toml, Gradle, or --classes.
type WorkspaceTarget struct {
	RootDir        string
	Mode           string // "smie", "gradle", "classes"
	ImplicitSubdir string // populated when user invokes smie analyze inside a submodule directory
	Modules        []ModuleTarget
	ServiceClasses []string // META-INF/services/* and META-INF/spring/*.imports entries
	CompilerCp     []string // optional: populated when smie.toml build ran
}

var (
	reGradleInclude    = regexp.MustCompile(`include\s*\(([^)]+)\)`)
	reGradleQuoted     = regexp.MustCompile(`"([^"]+)"|'([^']+)'`)
	reGradleProjDir    = regexp.MustCompile(`project\(\s*"([^"]+)"\s*\)\.projectDir\s*=\s*file\(\s*"([^"]+)"\s*\)`)
	reGradleBuildDir   = regexp.MustCompile(`":([^"]+)"\s*->\s*\{[^}]*buildDirectory\.set\([^"]*\.dir\(\s*"([^"]+)"\s*\)`)
	reGradleLineCom    = regexp.MustCompile(`(?m)//.*$`)
	reGradleBlockCom   = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

// Discover inspects dir and options to locate all modules, bytecode inputs, source roots, and generated sources.
func Discover(opts Options) (*WorkspaceTarget, error) {
	startDir := opts.Dir
	if startDir == "" {
		startDir = "."
	}
	absStart, err := filepath.Abs(startDir)
	if err != nil {
		return nil, err
	}

	// 1. Explicit --classes mode
	if len(opts.ClassInputs) > 0 {
		return discoverExplicitClasses(absStart, opts.ClassInputs)
	}

	// 2. Auto-detect smie.toml vs Gradle
	if !opts.ForceGradle {
		// Check if absStart itself has settings.gradle(.kts) WITHOUT smie.toml — prefer Gradle for that exact repo
		// (important for nested repos like reai/social-media-and-ads-platform if a parent ever had smie.toml).
		hasLocalGradle := fileExists(filepath.Join(absStart, "settings.gradle.kts")) || fileExists(filepath.Join(absStart, "settings.gradle"))
		hasLocalSmie := fileExists(filepath.Join(absStart, "smie.toml"))
		if hasLocalSmie || !hasLocalGradle {
			if smieRoot, err := config.FindRoot(absStart); err == nil {
				// Make sure there isn't a closer Gradle root between smieRoot and absStart
				gradleRoot, gradleOK := findGradleRoot(absStart)
				if !gradleOK || len(smieRoot) >= len(gradleRoot) {
					return discoverSmieWorkspace(smieRoot, absStart, opts)
				}
			}
		}
	}

	// 3. Gradle discovery
	gradleRoot, ok := findGradleRoot(absStart)
	if !ok {
		return nil, fmt.Errorf("no smie.toml or Gradle project found in %s (use --classes to analyze arbitrary class directories or JARs)", absStart)
	}
	return discoverGradleWorkspace(gradleRoot, absStart)
}

func discoverExplicitClasses(absDir string, classInputs []string) (*WorkspaceTarget, error) {
	resolved := make([]string, 0, len(classInputs))
	for _, raw := range classInputs {
		p := raw
		if !filepath.IsAbs(p) {
			p = filepath.Join(absDir, p)
		}
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("--classes path %q: %w", raw, err)
		}
		resolved = append(resolved, p)
	}

	var srcDirs []string
	for _, rel := range []string{"src/main/kotlin", "src/main/java"} {
		cand := filepath.Join(absDir, rel)
		if dirExists(cand) {
			srcDirs = append(srcDirs, cand)
		}
	}

	mod := ModuleTarget{
		ID:          filepath.Base(absDir),
		Dir:         absDir,
		RelDir:      ".",
		ClassInputs: resolved,
		SourceDirs:  srcDirs,
	}
	return &WorkspaceTarget{
		RootDir: absDir,
		Mode:    "classes",
		Modules: []ModuleTarget{mod},
	}, nil
}

func discoverSmieWorkspace(rootDir, absStart string, opts Options) (*WorkspaceTarget, error) {
	proj, err := config.Load(rootDir)
	if err != nil {
		return nil, err
	}

	implicitSubdir := ""
	if rel, err := filepath.Rel(rootDir, absStart); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		implicitSubdir = filepath.ToSlash(rel)
	}

	var buildRes *graph.BuildResult
	var compilerCp []string
	if !opts.NoBuild {
		unlock, err := graph.LockWorktree(proj.RootDir)
		if err != nil {
			return nil, err
		}
		buildRes, err = graph.Build(proj, graph.BuildOptions{
			Jobs:    opts.Jobs,
			NoCache: opts.NoCache,
			Lock:    maven.UpdateLock,
		})
		unlock()
		if err != nil {
			return nil, fmt.Errorf("smie build before analyze: %w", err)
		}
		if !buildRes.OK {
			return nil, fmt.Errorf("build failed; fix compilation errors before running smie analyze (or pass --no-build to analyze previous outputs)")
		}
		compilerCp, _ = graph.CompilerClasspath(proj, buildRes.Deps)
	}

	serviceClasses := make(map[string]bool)
	modules := make([]ModuleTarget, 0, len(proj.ModuleOrder))
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		var classInputs []string
		cacheKey := ""
		if buildRes != nil {
			if mr := buildRes.Modules[id]; mr != nil {
				cacheKey = mr.CacheKey
				jp := mr.JarPath
				if mr.CachedJarPath != "" {
					jp = mr.CachedJarPath
				}
				if jp != "" && fileExists(jp) {
					classInputs = append(classInputs, jp)
				}
			}
		} else {
			// Fallback to existing .smie/out/<safeName>.jar
			safe := strings.ReplaceAll(id, ":", "_")
			jp := filepath.Join(rootDir, ".smie", "out", safe+".jar")
			if fileExists(jp) {
				classInputs = append(classInputs, jp)
			}
		}

		var srcDirs []string
		for _, sd := range m.SrcDirs {
			abs := proj.Path(m, sd)
			if dirExists(abs) {
				srcDirs = append(srcDirs, abs)
			}
		}
		for _, rd := range m.ResourceDirs {
			collectServiceClasses(proj.Path(m, rd), serviceClasses)
		}
		genDir := filepath.Join(rootDir, ".smie", "gen", strings.ReplaceAll(id, ":", "_"))
		genSources := collectGeneratedFileNames(genDir)

		relDir := filepath.ToSlash(m.RelDir)
		modules = append(modules, ModuleTarget{
			ID:               id,
			Dir:              m.Dir,
			RelDir:           relDir,
			ClassInputs:      classInputs,
			SourceDirs:       srcDirs,
			GeneratedSources: genSources,
			CacheKey:         cacheKey,
		})
	}

	return &WorkspaceTarget{
		RootDir:        rootDir,
		Mode:           "smie",
		ImplicitSubdir: implicitSubdir,
		Modules:        modules,
		ServiceClasses: sortedKeys(serviceClasses),
		CompilerCp:     compilerCp,
	}, nil
}

func findGradleRoot(startDir string) (string, bool) {
	dir := startDir
	var fallbackBuild string
	for {
		if fileExists(filepath.Join(dir, "settings.gradle.kts")) || fileExists(filepath.Join(dir, "settings.gradle")) {
			return dir, true
		}
		if fallbackBuild == "" && (fileExists(filepath.Join(dir, "build.gradle.kts")) || fileExists(filepath.Join(dir, "build.gradle"))) {
			fallbackBuild = dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if fallbackBuild != "" {
		return fallbackBuild, true
	}
	return "", false
}

func discoverGradleWorkspace(rootDir, absStart string) (*WorkspaceTarget, error) {
	implicitSubdir := ""
	if rel, err := filepath.Rel(rootDir, absStart); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		implicitSubdir = filepath.ToSlash(rel)
	}

	settingsPath := filepath.Join(rootDir, "settings.gradle.kts")
	if !fileExists(settingsPath) {
		settingsPath = filepath.Join(rootDir, "settings.gradle")
	}

	type gradleMod struct {
		id       string
		dir      string
		relDir   string
		buildDir string
	}
	var gmods []gradleMod

	if fileExists(settingsPath) {
		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			return nil, err
		}
		cleaned := reGradleBlockCom.ReplaceAllString(string(raw), "")
		cleaned = reGradleLineCom.ReplaceAllString(cleaned, "")

		// Parse custom projectDir overrides: project(":foo").projectDir = file("../foo")
		customDirs := make(map[string]string)
		for _, m := range reGradleProjDir.FindAllStringSubmatch(cleaned, -1) {
			id := strings.TrimPrefix(m[1], ":")
			customDirs[id] = m[2]
		}
		// Parse custom buildDirectory overrides: ":logging" -> { layout.buildDirectory.set(...dir("build/logging")) }
		customBuildDirs := make(map[string]string)
		for _, m := range reGradleBuildDir.FindAllStringSubmatch(cleaned, -1) {
			id := strings.TrimPrefix(m[1], ":")
			customBuildDirs[id] = filepath.Join(rootDir, filepath.FromSlash(m[2]))
		}

		seen := make(map[string]bool)
		for _, m := range reGradleInclude.FindAllStringSubmatch(cleaned, -1) {
			for _, q := range reGradleQuoted.FindAllStringSubmatch(m[1], -1) {
				tok := q[1]
				if tok == "" {
					tok = q[2]
				}
				id := strings.TrimPrefix(tok, ":")
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true

				var modDir, relDir string
				if custom, ok := customDirs[id]; ok {
					modDir = filepath.Clean(filepath.Join(rootDir, filepath.FromSlash(custom)))
					relDir = filepath.ToSlash(custom)
				} else {
					relDir = strings.ReplaceAll(id, ":", "/")
					modDir = filepath.Join(rootDir, filepath.FromSlash(relDir))
				}
				if !dirExists(modDir) {
					continue
				}
				bdir := filepath.Join(modDir, "build")
				if cb, ok := customBuildDirs[id]; ok && dirExists(cb) {
					bdir = cb
				}
				gmods = append(gmods, gradleMod{id: id, dir: modDir, relDir: relDir, buildDir: bdir})
			}
		}
	}

	// Single-module Gradle project (no include(...) in settings.gradle.kts, or root itself has src/main)
	if len(gmods) == 0 || dirExists(filepath.Join(rootDir, "src", "main")) {
		hasRoot := false
		for _, g := range gmods {
			if g.dir == rootDir {
				hasRoot = true
				break
			}
		}
		if !hasRoot && (len(gmods) == 0 || dirExists(filepath.Join(rootDir, "src", "main"))) {
			gmods = append(gmods, gradleMod{
				id:       filepath.Base(rootDir),
				dir:      rootDir,
				relDir:   ".",
				buildDir: filepath.Join(rootDir, "build"),
			})
		}
	}

	sort.Slice(gmods, func(i, j int) bool { return gmods[i].id < gmods[j].id })

	serviceClasses := make(map[string]bool)
	modules := make([]ModuleTarget, 0, len(gmods))
	for _, gm := range gmods {
		var classInputs []string
		ktMain := filepath.Join(gm.buildDir, "classes", "kotlin", "main")
		javaMain := filepath.Join(gm.buildDir, "classes", "java", "main")
		if dirExists(ktMain) {
			classInputs = append(classInputs, ktMain)
		}
		if dirExists(javaMain) {
			classInputs = append(classInputs, javaMain)
		}
		// Fallback to non-boot plain JARs in build/libs/*.jar if no classes dirs exist
		if len(classInputs) == 0 {
			libsDir := filepath.Join(gm.buildDir, "libs")
			if jars, err := filepath.Glob(filepath.Join(libsDir, "*.jar")); err == nil {
				sort.Strings(jars)
				for _, jp := range jars {
					base := filepath.Base(jp)
					if strings.HasSuffix(base, "-sources.jar") || strings.HasSuffix(base, "-javadoc.jar") {
						continue
					}
					if isSpringBootFatJar(jp) {
						continue
					}
					classInputs = append(classInputs, jp)
				}
			}
		}

		var srcDirs []string
		for _, rel := range []string{"src/main/kotlin", "src/main/java"} {
			sd := filepath.Join(gm.dir, rel)
			if dirExists(sd) {
				srcDirs = append(srcDirs, sd)
			}
		}
		collectServiceClasses(filepath.Join(gm.dir, "src", "main", "resources"), serviceClasses)
		genSources := collectGeneratedFileNames(filepath.Join(gm.buildDir, "generated"))

		modules = append(modules, ModuleTarget{
			ID:               gm.id,
			Dir:              gm.dir,
			RelDir:           gm.relDir,
			ClassInputs:      classInputs,
			SourceDirs:       srcDirs,
			GeneratedSources: genSources,
		})
	}

	return &WorkspaceTarget{
		RootDir:        rootDir,
		Mode:           "gradle",
		ImplicitSubdir: implicitSubdir,
		Modules:        modules,
		ServiceClasses: sortedKeys(serviceClasses),
	}, nil
}

func isSpringBootFatJar(jarPath string) bool {
	r, err := zip.OpenReader(jarPath)
	if err != nil {
		return false
	}
	defer r.Close()
	for _, f := range r.File {
		if strings.HasPrefix(f.Name, "BOOT-INF/") {
			return true
		}
	}
	return false
}

func collectGeneratedFileNames(genRoot string) []string {
	if !dirExists(genRoot) {
		return nil
	}
	seen := make(map[string]bool)
	_ = filepath.WalkDir(genRoot, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		name := de.Name()
		if strings.HasSuffix(name, ".kt") || strings.HasSuffix(name, ".java") {
			seen[name] = true
		}
		return nil
	})
	return sortedKeys(seen)
}

func collectServiceClasses(resDir string, out map[string]bool) {
	if !dirExists(resDir) {
		return
	}
	// META-INF/services/*
	svcDir := filepath.Join(resDir, "META-INF", "services")
	if entries, err := os.ReadDir(svcDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			readClassListFile(filepath.Join(svcDir, e.Name()), out)
		}
	}
	// META-INF/spring/*.imports
	springDir := filepath.Join(resDir, "META-INF", "spring")
	if entries, err := os.ReadDir(springDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".imports") {
				readClassListFile(filepath.Join(springDir, e.Name()), out)
			}
		}
	}
}

func readClassListFile(path string, out map[string]bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line != "" && !strings.ContainsAny(line, " \t=") {
			out[line] = true
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
