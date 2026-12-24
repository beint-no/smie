package analyzer

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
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

// WorkspaceTarget is the full analysis target discovered from smie.toml or --classes.
type WorkspaceTarget struct {
	RootDir        string
	Mode           string // "smie" or "classes"
	ImplicitSubdir string // populated when user invokes smie analyze inside a submodule directory
	Modules        []ModuleTarget
	ServiceClasses []string // META-INF/services/* and META-INF/spring/*.imports entries
	CompilerCp     []string // optional: populated when smie.toml build ran
}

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

	if len(opts.ClassInputs) > 0 {
		return discoverExplicitClasses(absStart, opts.ClassInputs)
	}

	root, err := config.FindRoot(absStart)
	if err != nil {
		return nil, fmt.Errorf("%w (use --classes to analyze class directories or JARs)", err)
	}
	return discoverSmieWorkspace(root, absStart, opts)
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
