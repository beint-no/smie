package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	DefaultKotlinVersion = "2.1.20"
	DefaultJVMTarget     = "21"
	DefaultJUnitVersion  = "1.12.2"
	DefaultMavenRepo     = "https://repo1.maven.org/maven2"
)

// WorkspaceConfig represents the root smie.toml file.
type WorkspaceConfig struct {
	Workspace    WorkspaceSection  `toml:"workspace"`
	Defaults     ModuleDefaults    `toml:"defaults"`
	Dependencies map[string]string `toml:"dependencies"`
	BOMs         map[string]string `toml:"boms"`

	// Single-module fields if root smie.toml is also a module.
	Name             string   `toml:"name"`
	Type             string   `toml:"type"`
	Main             string   `toml:"main"`
	Deps             []string `toml:"deps"`
	APIDeps          []string `toml:"api_deps"`
	CompileOnlyDeps  []string `toml:"compile_only"`
	RuntimeOnlyDeps  []string `toml:"runtime_only"`
	TestDeps         []string `toml:"test_deps"`
	Exclude          []string `toml:"exclude"`
	Plugins          []string `toml:"plugins"`
	KotlinArgs       []string `toml:"kotlin_args"`
	JavacArgs        []string `toml:"javac_args"`
	SrcDirs          []string `toml:"src_dirs"`
	ResourceDirs     []string `toml:"resource_dirs"`
	TestSrcDirs      []string `toml:"test_src_dirs"`
	TestResourceDirs []string `toml:"test_resource_dirs"`
}

type WorkspaceSection struct {
	Name         string   `toml:"name"`
	Kotlin       string   `toml:"kotlin"`
	JVM          string   `toml:"jvm"`
	JUnit        string   `toml:"junit"`
	Repositories []string `toml:"repositories"`
	Modules      []string `toml:"modules"`
}

type ModuleDefaults struct {
	KotlinArgs []string `toml:"kotlin_args"`
	JavacArgs  []string `toml:"javac_args"`
	Plugins    []string `toml:"plugins"`
	TestDeps   []string `toml:"test_deps"`
}

// ModuleConfig represents a single module's smie.toml.
type ModuleConfig struct {
	Name             string   `toml:"name"`
	Type             string   `toml:"type"`
	Main             string   `toml:"main"`
	Deps             []string `toml:"deps"`
	APIDeps          []string `toml:"api_deps"`
	CompileOnlyDeps  []string `toml:"compile_only"`
	RuntimeOnlyDeps  []string `toml:"runtime_only"`
	TestDeps         []string `toml:"test_deps"`
	Exclude          []string `toml:"exclude"`
	Plugins          []string `toml:"plugins"`
	KotlinArgs       []string `toml:"kotlin_args"`
	JavacArgs        []string `toml:"javac_args"`
	SrcDirs          []string `toml:"src_dirs"`
	ResourceDirs     []string `toml:"resource_dirs"`
	TestSrcDirs      []string `toml:"test_src_dirs"`
	TestResourceDirs []string `toml:"test_resource_dirs"`
}

// Module is the resolved, normalized representation of a buildable module.
type Module struct {
	ID               string   // e.g. "brreg" or "domain-registrar:norid-integration"
	Dir              string   // absolute path to module directory
	RelDir           string   // path relative to workspace root
	Type             string   // "library" or "app"
	Main             string
	ProjectDeps       []string // internal module IDs (without leading ':')
	ProjectAPIDeps    []string // internal module IDs exported transitively
	MavenDeps         []string // resolved group:artifact[:version]
	MavenAPIDeps      []string // exported Maven coords
	CompileOnlyMaven  []string
	RuntimeOnlyMaven  []string
	TestProjectDeps   []string
	TestMavenDeps     []string
	Exclude           map[string]bool
	Plugins          []string
	KotlinArgs       []string
	JavacArgs        []string
	SrcDirs          []string
	ResourceDirs     []string
	TestSrcDirs      []string
	TestResourceDirs []string
}

// Project is the fully loaded workspace + all modules.
type Project struct {
	RootDir      string
	Name         string
	Kotlin       string
	JVM          string
	JUnit        string
	Repositories []string
	BOMs         []string
	Modules      map[string]*Module
	ModuleOrder  []string // sorted module IDs
}

// FindRoot walks up from startDir looking for smie.toml.
func FindRoot(startDir string) (string, error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", err
	}
	var deepest string
	for {
		candidate := filepath.Join(dir, "smie.toml")
		if _, err := os.Stat(candidate); err == nil {
			deepest = dir
			// Check if this smie.toml has a [workspace] section; if so, it's definitely the root.
			var probe struct {
				Workspace WorkspaceSection `toml:"workspace"`
			}
			if _, decErr := toml.DecodeFile(candidate, &probe); decErr == nil {
				if probe.Workspace.Name != "" || len(probe.Workspace.Modules) > 0 || probe.Workspace.Kotlin != "" {
					return dir, nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if deepest != "" {
		return deepest, nil
	}
	return "", fmt.Errorf("no smie.toml found in %s or any parent directory", startDir)
}

// Load reads the workspace smie.toml and all declared module smie.toml files.
func Load(rootDir string) (*Project, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	rootFile := filepath.Join(absRoot, "smie.toml")
	var ws WorkspaceConfig
	if _, err := toml.DecodeFile(rootFile, &ws); err != nil {
		return nil, fmt.Errorf("parse %s: %w", rootFile, err)
	}

	kotlinVer := ws.Workspace.Kotlin
	if kotlinVer == "" {
		kotlinVer = DefaultKotlinVersion
	}
	jvmVer := ws.Workspace.JVM
	if jvmVer == "" {
		jvmVer = DefaultJVMTarget
	}
	junitVer := ws.Workspace.JUnit
	if junitVer == "" {
		junitVer = DefaultJUnitVersion
	}
	repos := ws.Workspace.Repositories
	if len(repos) == 0 {
		repos = []string{DefaultMavenRepo}
	}
	wsName := ws.Workspace.Name
	if wsName == "" {
		wsName = filepath.Base(absRoot)
	}

	boms := make([]string, 0, len(ws.BOMs))
	for _, coord := range ws.BOMs {
		boms = append(boms, coord)
	}
	sort.Strings(boms)

	proj := &Project{
		RootDir:      absRoot,
		Name:         wsName,
		Kotlin:       kotlinVer,
		JVM:          jvmVer,
		JUnit:        junitVer,
		Repositories: repos,
		BOMs:         boms,
		Modules:      make(map[string]*Module),
	}

	// Single-module workspace
	if len(ws.Workspace.Modules) == 0 {
		mc := ModuleConfig{
			Name:             ws.Name,
			Type:             ws.Type,
			Main:             ws.Main,
			Deps:             ws.Deps,
			APIDeps:          ws.APIDeps,
			TestDeps:         ws.TestDeps,
			Plugins:          ws.Plugins,
			KotlinArgs:       ws.KotlinArgs,
			JavacArgs:        ws.JavacArgs,
			SrcDirs:          ws.SrcDirs,
			ResourceDirs:     ws.ResourceDirs,
			TestSrcDirs:      ws.TestSrcDirs,
			TestResourceDirs: ws.TestResourceDirs,
		}
		if mc.Name == "" {
			mc.Name = wsName
		}
		mod, err := buildModule(mc.Name, absRoot, ".", mc, &ws)
		if err != nil {
			return nil, err
		}
		proj.Modules[mod.ID] = mod
		proj.ModuleOrder = []string{mod.ID}
		return proj, nil
	}

	// Multi-module workspace: expand module paths/globs
	seen := make(map[string]bool)
	for _, pattern := range ws.Workspace.Modules {
		relPattern := strings.ReplaceAll(strings.TrimPrefix(pattern, ":"), ":", string(filepath.Separator))
		absPattern := filepath.Join(absRoot, relPattern)
		matches, err := filepath.Glob(absPattern)
		if err != nil {
			return nil, fmt.Errorf("invalid module glob %q: %w", pattern, err)
		}
		if len(matches) == 0 {
			// Treat as literal directory path so we give a clear error if missing
			matches = []string{absPattern}
		}
		for _, modDir := range matches {
			info, err := os.Stat(modDir)
			if err != nil || !info.IsDir() {
				return nil, fmt.Errorf("module directory %q does not exist", modDir)
			}
			relDir, err := filepath.Rel(absRoot, modDir)
			if err != nil {
				return nil, err
			}
			modID := strings.ReplaceAll(filepath.ToSlash(relDir), "/", ":")
			if seen[modID] {
				continue
			}
			seen[modID] = true

			var mc ModuleConfig
			modFile := filepath.Join(modDir, "smie.toml")
			if _, err := os.Stat(modFile); err == nil {
				if _, err := toml.DecodeFile(modFile, &mc); err != nil {
					return nil, fmt.Errorf("parse %s: %w", modFile, err)
				}
			}
			mod, err := buildModule(modID, modDir, relDir, mc, &ws)
			if err != nil {
				return nil, err
			}
			proj.Modules[mod.ID] = mod
			proj.ModuleOrder = append(proj.ModuleOrder, mod.ID)
		}
	}
	sort.Strings(proj.ModuleOrder)

	// Validate internal project dependencies
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		for _, dep := range m.ProjectDeps {
			if _, ok := proj.Modules[dep]; !ok {
				return nil, fmt.Errorf("module %q depends on unknown module %q", id, dep)
			}
		}
		for _, dep := range m.ProjectAPIDeps {
			if _, ok := proj.Modules[dep]; !ok {
				return nil, fmt.Errorf("module %q api_deps references unknown module %q", id, dep)
			}
		}
		for _, dep := range m.TestProjectDeps {
			if _, ok := proj.Modules[dep]; !ok {
				return nil, fmt.Errorf("module %q test_deps references unknown module %q", id, dep)
			}
		}
	}

	return proj, nil
}

func buildModule(id, dir, relDir string, mc ModuleConfig, ws *WorkspaceConfig) (*Module, error) {
	modType := mc.Type
	if modType == "" {
		if mc.Main != "" {
			modType = "app"
		} else {
			modType = "library"
		}
	}

	srcDirs := mc.SrcDirs
	if len(srcDirs) == 0 {
		srcDirs = []string{"src/main/kotlin", "src/main/java"}
	}
	resDirs := mc.ResourceDirs
	if len(resDirs) == 0 {
		resDirs = []string{"src/main/resources"}
	}
	testSrcDirs := mc.TestSrcDirs
	if len(testSrcDirs) == 0 {
		testSrcDirs = []string{"src/test/kotlin", "src/test/java"}
	}
	testResDirs := mc.TestResourceDirs
	if len(testResDirs) == 0 {
		testResDirs = []string{"src/test/resources"}
	}

	m := &Module{
		ID:               id,
		Dir:              dir,
		RelDir:           relDir,
		Type:             modType,
		Main:             mc.Main,
		Plugins:          mergeUnique(ws.Defaults.Plugins, mc.Plugins),
		KotlinArgs:       mergeUnique(ws.Defaults.KotlinArgs, mc.KotlinArgs),
		JavacArgs:        mergeUnique(ws.Defaults.JavacArgs, mc.JavacArgs),
		SrcDirs:          srcDirs,
		ResourceDirs:     resDirs,
		TestSrcDirs:      testSrcDirs,
		TestResourceDirs: testResDirs,
		Exclude:          make(map[string]bool),
	}
	for _, ex := range mc.Exclude {
		m.Exclude[ex] = true
	}

	classifyDep := func(raw string, projOut, mavenOut *[]string) error {
		if strings.HasPrefix(raw, ":") {
			*projOut = append(*projOut, strings.TrimPrefix(raw, ":"))
			return nil
		}
		if strings.Contains(raw, ":") {
			*mavenOut = append(*mavenOut, raw)
			return nil
		}
		if resolved, ok := ws.Dependencies[raw]; ok {
			*mavenOut = append(*mavenOut, resolved)
			return nil
		}
		return fmt.Errorf("module %q: unknown dependency alias %q (not in [dependencies] and not a :module or group:artifact)", id, raw)
	}

	for _, d := range mc.Deps {
		if err := classifyDep(d, &m.ProjectDeps, &m.MavenDeps); err != nil {
			return nil, err
		}
	}
	for _, d := range mc.APIDeps {
		if err := classifyDep(d, &m.ProjectAPIDeps, &m.MavenAPIDeps); err != nil {
			return nil, err
		}
		// API deps are also compile/runtime deps for this module
		if strings.HasPrefix(d, ":") {
			m.ProjectDeps = appendUnique(m.ProjectDeps, strings.TrimPrefix(d, ":"))
		} else if strings.Contains(d, ":") {
			m.MavenDeps = appendUnique(m.MavenDeps, d)
		} else if resolved, ok := ws.Dependencies[d]; ok {
			m.MavenDeps = appendUnique(m.MavenDeps, resolved)
		}
	}
	for _, d := range mc.CompileOnlyDeps {
		var dummy []string
		if err := classifyDep(d, &dummy, &m.CompileOnlyMaven); err != nil {
			return nil, err
		}
	}
	for _, d := range mc.RuntimeOnlyDeps {
		var dummy []string
		if err := classifyDep(d, &dummy, &m.RuntimeOnlyMaven); err != nil {
			return nil, err
		}
	}
	allTestDeps := append([]string{}, ws.Defaults.TestDeps...)
	allTestDeps = append(allTestDeps, mc.TestDeps...)
	for _, d := range allTestDeps {
		if err := classifyDep(d, &m.TestProjectDeps, &m.TestMavenDeps); err != nil {
			return nil, err
		}
	}

	return m, nil
}

func mergeUnique(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}
	return append(slice, item)
}
