package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	// Smie targets JDK 27 exclusively (no legacy JDK compatibility branches).
	JVMTarget            = "27"
	DefaultKotlinVersion = "2.5.20-Beta1"
	oldestLibrary        = 7
	DefaultKSPVersion    = "2.3.16"
	DefaultJUnitVersion  = "6.1.3"
	DefaultMavenRepo     = "https://repo1.maven.org/maven2"
)

// WorkspaceConfig represents the root smie.toml file.
type WorkspaceConfig struct {
	Workspace    WorkspaceSection  `toml:"workspace"`
	Defaults     ModuleDefaults    `toml:"defaults"`
	Dependencies map[string]string `toml:"dependencies"`
	BOMs         map[string]string `toml:"boms"`
	Overrides    map[string]string `toml:"overrides"`
	Publish      *PublishConfig    `toml:"publish"`
	Checks       []CheckConfig     `toml:"checks"`

	// Single-module fields if root smie.toml is also a module.
	Name                 string            `toml:"name"`
	Type                 string            `toml:"type"`
	Main                 string            `toml:"main"`
	KotlinOnly           bool              `toml:"kotlin_only"`
	NoDefaultDeps        bool              `toml:"no_default_deps"`
	Deps                 []string          `toml:"deps"`
	APIDeps              []string          `toml:"api_deps"`
	CompileOnlyDeps      []string          `toml:"compile_only"`
	RuntimeOnlyDeps      []string          `toml:"runtime_only"`
	TestDeps             []string          `toml:"test_deps"`
	TestRuntimeOnlyDeps  []string          `toml:"test_runtime_only"`
	AnnotationProcessors []string          `toml:"annotation_processors"`
	Exclude              []string          `toml:"exclude"`
	Plugins              []string          `toml:"plugins"`
	KotlinArgs           []string          `toml:"kotlin_args"`
	JavacArgs            []string          `toml:"javac_args"`
	TestJVMArgs          []string          `toml:"test_jvm_args"`
	SrcDirs              []string          `toml:"src_dirs"`
	ResourceDirs         []string          `toml:"resource_dirs"`
	ResourceExcludes     []string          `toml:"resource_excludes"`
	ResourcePaths        map[string]string `toml:"resource_paths"` // files or directories to put at another path in the JAR
	TestSrcDirs          []string          `toml:"test_src_dirs"`
	TestResourceDirs     []string          `toml:"test_resource_dirs"`
	TestInputs           []string          `toml:"test_inputs"` // other files and directories the tests read
	TestRuns             []TestRun         `toml:"test_runs"`
	Vev                  *VevConfig        `toml:"vev"`
	Thim                 *ThimConfig       `toml:"thim"`
	Riss                 *RissConfig       `toml:"riss"`
	Pgway                *PgwayConfig      `toml:"pgway"`
	KSP                  *KSPConfig        `toml:"ksp"`
	SpringBoot           *SpringBootConfig `toml:"spring_boot"`
	Dev                  *DevConfig        `toml:"dev"`
	Generators           []GeneratorConfig `toml:"generators"`
}

type WorkspaceSection struct {
	Name         string            `toml:"name"`
	Group        string            `toml:"group"`
	Version      string            `toml:"version"`
	Kotlin       string            `toml:"kotlin"`
	KSP          string            `toml:"ksp"`
	SpringBoot   string            `toml:"spring_boot"`
	Vev          string            `toml:"vev"`
	Thim         string            `toml:"thim"`
	Riss         string            `toml:"riss"`
	Pgway        string            `toml:"pgway"`
	JUnit        string            `toml:"junit"`
	Repositories []string          `toml:"repositories"`
	Modules      []string          `toml:"modules"`
	ModuleDirs   map[string]string `toml:"module_dirs"`
}

type ModuleDefaults struct {
	Deps                 []string `toml:"deps"`
	APIDeps              []string `toml:"api_deps"`
	CompileOnlyDeps      []string `toml:"compile_only"`
	RuntimeOnlyDeps      []string `toml:"runtime_only"`
	TestDeps             []string `toml:"test_deps"`
	TestRuntimeOnlyDeps  []string `toml:"test_runtime_only"`
	AnnotationProcessors []string `toml:"annotation_processors"`
	Exclude              []string `toml:"exclude"`
	Plugins              []string `toml:"plugins"`
	KotlinArgs           []string `toml:"kotlin_args"`
	JavacArgs            []string `toml:"javac_args"`
	TestJVMArgs          []string `toml:"test_jvm_args"`
	TestWorkingDir       string   `toml:"test_working_dir"` // "module" (default) or "root"
	VevMigrations        string   `toml:"vev_migrations"`
	VevPackagePrefix     string   `toml:"vev_package_prefix"`
	VevCallGraphPackages []string `toml:"vev_call_graph_packages"`
	VevTenantBinders     []string `toml:"vev_tenant_binders"`
}

type VevConfig struct {
	Enabled           bool     `toml:"enabled"`
	Package           string   `toml:"package"`
	ClassName         string   `toml:"class_name"`
	Migrations        string   `toml:"migrations"`
	Queries           string   `toml:"queries"`
	Fixtures          string   `toml:"fixtures"`
	VerifyQueryUsage  *bool    `toml:"verify_query_usage"`
	VerifyTableUsage  bool     `toml:"verify_table_usage"`
	VerifyCallGraph   bool     `toml:"verify_call_graph"`
	CallGraphPackages []string `toml:"call_graph_packages"`
	TenantBinders     []string `toml:"tenant_binders"`
	IgnoredTables     []string `toml:"ignored_tables"`
	Schemas           []string `toml:"schemas"`
}

type ThimConfig struct {
	Enabled                    bool     `toml:"enabled"`
	Templates                  string   `toml:"templates"`
	Messages                   string   `toml:"messages"`
	DefaultLocale              string   `toml:"default_locale"`
	SupportedLocales           []string `toml:"supported_locales"`
	GeneratedPackage           string   `toml:"generated_package"`
	RegistryName               string   `toml:"registry_name"`
	ModelPackages              []string `toml:"model_packages"`
	StrictTemplates            *bool    `toml:"strict_templates"`
	FailOnUnusedMessages       *bool    `toml:"fail_on_unused_messages"`
	FailOnUnusedFragments      *bool    `toml:"fail_on_unused_fragments"`
	ValidateRoutes             *bool    `toml:"validate_routes"`
	GenerateRoutes             bool     `toml:"generate_routes"`
	RoutesName                 string   `toml:"routes_name"`
	GenerateMessages           *bool    `toml:"generate_messages"`
	MessagesName               string   `toml:"messages_name"`
	TrustedPaths               []string `toml:"trusted_paths"`
	StrictModels               *bool    `toml:"strict_models"`
	ForbiddenModelAnnotations  []string `toml:"forbidden_model_annotations"`
	CSS                        string   `toml:"css"`
	ExternalCSS                []string `toml:"external_css"`
	CSSUsage                   []string `toml:"css_usage"`
	RuntimeCSSClasses          []string `toml:"runtime_css_classes"`
	RuntimeIDs                 []string `toml:"runtime_ids"`
	IgnoredCSSVariablePrefixes []string `toml:"ignored_css_variable_prefixes"`
	CheckedCSSClassPrefixes    []string `toml:"checked_css_class_prefixes"`
	FailOnUnusedCSS            *bool    `toml:"fail_on_unused_css"`
	FailOnUnusedCSSVariables   *bool    `toml:"fail_on_unused_css_variables"`
	FailOnUnstyledCSS          *bool    `toml:"fail_on_unstyled_css"`
	FailOnBrokenIDReferences   *bool    `toml:"fail_on_broken_id_references"`
}

type RissConfig struct {
	Enabled                  bool              `toml:"enabled"`
	Catalog                  *bool             `toml:"catalog"`
	Validation               *bool             `toml:"validation"`
	GeneratedPackage         string            `toml:"generated_package"`
	RegistryName             string            `toml:"registry_name"`
	ValidatorRegistryName    string            `toml:"validator_registry_name"`
	SpecName                 string            `toml:"spec_name"`
	ScanPackages             []string          `toml:"scan_packages"`
	Paths                    []string          `toml:"paths"`
	ExcludePaths             []string          `toml:"exclude_paths"`
	Title                    string            `toml:"title"`
	Version                  string            `toml:"version"`
	Strict                   *bool             `toml:"strict"`
	LintBannedNamesFile      string            `toml:"lint_banned_names_file"`
	LintBannedNames          map[string]string `toml:"lint_banned_names"`
	LintBannedNamePatterns   map[string]string `toml:"lint_banned_name_patterns"`
	LintBannedSchemaSuffixes []string          `toml:"lint_banned_schema_suffixes"`
	LintEnumPattern          string            `toml:"lint_enum_pattern"`
	LintFormatBySuffix       map[string]string `toml:"lint_format_by_suffix"`
	LintPageSchemaPrefix     string            `toml:"lint_page_schema_prefix"`
	LintPositiveIDs          bool              `toml:"lint_positive_ids"`
	LintKebabPaths           bool              `toml:"lint_kebab_paths"`
	LintRequireSummary       bool              `toml:"lint_require_summary"`
	LintRequireValidReqBody  bool              `toml:"lint_require_valid_request_body"`
	LintRequireAuthorization bool              `toml:"lint_require_authorization"`
	LintAuthorizationAnns    []string          `toml:"lint_authorization_annotations"`
	LintPublicPaths          []string          `toml:"lint_public_paths"`
	LintBaseline             string            `toml:"lint_baseline"`
}

// PublishConfig says which modules are libraries for others and describes them on Maven Central.
type PublishConfig struct {
	Modules     []string `toml:"modules"` // in the workspace only
	Name        string   `toml:"name"`    // the workspace's name is followed by the module's, a module's own name is not
	Description string   `toml:"description"`
	URL         string   `toml:"url"` // the GitHub repository; source links and the developer follow from it
	Developer   string   `toml:"developer"`

	// Licences by name, with the address of their text. The default is Apache-2.0.
	Licenses map[string]string `toml:"licenses"`

	// Extra files for the module's sources JAR, for example the native code a bundled library was built from.
	SourcePaths map[string]string `toml:"source_paths"`
}

type PgwayConfig struct {
	Enabled                         bool     `toml:"enabled"`
	Migrations                      string   `toml:"migrations"`
	Schema                          string   `toml:"schema"`
	TenantColumn                    string   `toml:"tenant_column"`
	AllowedCrossTenantFKs           []string `toml:"allowed_cross_tenant_fks"`
	LintRedundantIndexes            *bool    `toml:"lint_redundant_indexes"`
	LintUnreferencedCompositeUnique *bool    `toml:"lint_unreferenced_composite_unique"`
	ForbidExplicitNames             bool     `toml:"forbid_explicit_names"`
}

type KSPConfig struct {
	Processors []string          `toml:"processors"` // coordinates, or ":module" for a processor in this workspace
	Args       map[string]string `toml:"args"`       // "$ROOT" is the workspace and "$MODULE" the module directory
	Inputs     []string          `toml:"inputs"`     // files and directories the processors read besides the sources
}

type SpringBootConfig struct {
	Enabled               bool     `toml:"enabled"`
	Main                  string   `toml:"main"`
	SpringComponentsIndex *bool    `toml:"spring_components_index"`
	RuntimeExcludes       []string `toml:"runtime_excludes"`
}

// DevConfig is what `smie run` and `smie dev-launch` add when they start an application from the worktree. Nothing in it
// reaches a JAR or a distribution.
type DevConfig struct {
	Deps       []string          `toml:"deps"`
	JVMArgs    []string          `toml:"jvm_args"`
	Classpath  []string          `toml:"classpath"`   // directories that come first on the class path
	WorkingDir string            `toml:"working_dir"` // default: the module directory
	Env        map[string]string `toml:"env"`         // "$ROOT" is the workspace, "@path" is the content of a file
}

type GeneratorConfig struct {
	Name             string   `toml:"name"`
	Kind             string   `toml:"kind"` // "quiz-data", "graphql", "java-exec", "exec"
	Inputs           []string `toml:"inputs"`
	OutputDir        string   `toml:"output_dir"`
	OutputKind       string   `toml:"output_kind"` // "kotlin", "java", "resources"
	ResourcesPrefix  string   `toml:"resources_prefix"`
	Package          string   `toml:"package"`
	Schema           string   `toml:"schema"`
	MainClass        string   `toml:"main_class"`
	ClasspathDeps    []string `toml:"classpath_deps"`
	Args             []string `toml:"args"`
	DependsOnModules []string `toml:"depends_on_modules"`
}

// TestRun runs some of a module's tests in a JVM of their own, or a main class from the test sources.
type TestRun struct {
	Name    string            `toml:"name"`
	Classes string            `toml:"classes"` // regular expression for the test classes, which then leave the default run
	Main    string            `toml:"main"`    // a main class that exits with an error code on failure
	Env     map[string]string `toml:"env"`
	JVMArgs []string          `toml:"jvm_args"`
}

type CheckConfig struct {
	Name   string            `toml:"name"`
	Kind   string            `toml:"kind"` // "image-resources", "agents-api-links", "conventions", "module-deps", "exec"
	Inputs []string          `toml:"inputs"`
	Args   []string          `toml:"args"`
	Config map[string]string `toml:"config"`
}

// ModuleConfig represents a single module's smie.toml.
type ModuleConfig struct {
	Name                 string            `toml:"name"`
	Type                 string            `toml:"type"`
	Main                 string            `toml:"main"`
	KotlinOnly           bool              `toml:"kotlin_only"`
	NoDefaultDeps        bool              `toml:"no_default_deps"`
	Deps                 []string          `toml:"deps"`
	APIDeps              []string          `toml:"api_deps"`
	CompileOnlyDeps      []string          `toml:"compile_only"`
	RuntimeOnlyDeps      []string          `toml:"runtime_only"`
	TestDeps             []string          `toml:"test_deps"`
	TestRuntimeOnlyDeps  []string          `toml:"test_runtime_only"`
	AnnotationProcessors []string          `toml:"annotation_processors"`
	Exclude              []string          `toml:"exclude"`
	Plugins              []string          `toml:"plugins"`
	KotlinArgs           []string          `toml:"kotlin_args"`
	JavacArgs            []string          `toml:"javac_args"`
	TestJVMArgs          []string          `toml:"test_jvm_args"`
	SrcDirs              []string          `toml:"src_dirs"`
	ResourceDirs         []string          `toml:"resource_dirs"`
	ResourceExcludes     []string          `toml:"resource_excludes"`
	ResourcePaths        map[string]string `toml:"resource_paths"` // files or directories to put at another path in the JAR
	TestSrcDirs          []string          `toml:"test_src_dirs"`
	TestResourceDirs     []string          `toml:"test_resource_dirs"`
	TestInputs           []string          `toml:"test_inputs"` // other files and directories the tests read
	TestRuns             []TestRun         `toml:"test_runs"`
	Vev                  *VevConfig        `toml:"vev"`
	Thim                 *ThimConfig       `toml:"thim"`
	Riss                 *RissConfig       `toml:"riss"`
	Pgway                *PgwayConfig      `toml:"pgway"`
	KSP                  *KSPConfig        `toml:"ksp"`
	SpringBoot           *SpringBootConfig `toml:"spring_boot"`
	Dev                  *DevConfig        `toml:"dev"`
	Publish              *PublishConfig    `toml:"publish"`
	Generators           []GeneratorConfig `toml:"generators"`
	Checks               []CheckConfig     `toml:"checks"`
}

// Module is the resolved, normalized representation of a buildable module.
type Module struct {
	ID                   string
	Dir                  string
	RelDir               string
	Type                 string // "library", "app", "spring-boot"
	Main                 string
	LaunchMain           string // what dev-launch and run start, when it is not Main
	KotlinOnly           bool
	ProjectDeps          []string
	ProjectAPIDeps       []string
	RuntimeProjectDeps   []string
	MavenDeps            []string
	MavenAPIDeps         []string
	CompileOnlyMaven     []string
	RuntimeOnlyMaven     []string
	TestProjectDeps      []string
	TestMavenDeps        []string
	TestRuntimeOnlyMaven []string
	AnnotationProcessors []string
	Exclude              map[string]bool
	RuntimeExclude       map[string]bool
	Plugins              []string
	KotlinArgs           []string
	JavacArgs            []string
	TestJVMArgs          []string
	TestWorkingDir       string
	SrcDirs              []string
	ResourceDirs         []string
	ResourceExcludes     []string
	ResourcePaths        map[string]string
	Published            bool
	TestSrcDirs          []string
	TestResourceDirs     []string
	TestInputs           []string
	TestRuns             []TestRun
	Vev                  *VevConfig
	Thim                 *ThimConfig
	Riss                 *RissConfig
	Pgway                *PgwayConfig
	KSP                  *KSPConfig
	SpringBoot           *SpringBootConfig
	Dev                  *DevConfig
	DevMaven             []string
	Publish              *PublishConfig
	Generators           []GeneratorConfig
	Checks               []CheckConfig
}

// Project is the fully loaded workspace + all modules.
type Project struct {
	RootDir      string
	Name         string
	Group        string
	Version      string
	Kotlin       string
	KSP          string
	SpringBoot   string
	Vev          string
	Thim         string
	Riss         string
	Pgway        string
	JVM          string
	JUnit        string
	Repositories []string
	BOMs         []string
	Dependencies map[string]string
	Overrides    map[string]string
	Publish      *PublishConfig
	Modules      map[string]*Module
	ModuleOrder  []string
	Checks       []CheckConfig
}

// Coordinate resolves an alias from [dependencies]; full coordinates are returned as they are.
func (p *Project) Coordinate(dep string) string {
	if c, ok := p.Dependencies[dep]; ok {
		return c
	}
	return dep
}

// ToolRoots returns the coordinates on a java-exec generator's classpath.
func (g GeneratorConfig) ToolRoots(p *Project) []string {
	out := make([]string, len(g.ClasspathDeps))
	for i, d := range g.ClasspathDeps {
		out[i] = p.Coordinate(d)
	}
	return out
}

// ArtifactID is the name a module is published under.
func (p *Project) ArtifactID(m *Module) string {
	if len(p.ModuleOrder) == 1 {
		return p.Name
	}
	return strings.ReplaceAll(m.ID, ":", "-")
}

// ArtifactTitle is the readable name of a published module.
func (p *Project) ArtifactTitle(m *Module) string {
	if m.Publish != nil && m.Publish.Name != "" {
		return m.Publish.Name
	}
	if p.Publish != nil && p.Publish.Name != "" {
		return p.Publish.Name + " " + p.ArtifactID(m)
	}
	return p.ArtifactID(m)
}

// ToolModules returns the workspace modules that run while this one is built: processors and generators.
func (m *Module) ToolModules() []string {
	var out []string
	add := func(refs []string) {
		for _, r := range refs {
			if id, ok := strings.CutPrefix(r, ":"); ok {
				out = appendUnique(out, id)
			}
		}
	}
	add(m.AnnotationProcessors)
	if m.KSP != nil {
		add(m.KSP.Processors)
	}
	for _, g := range m.Generators {
		add(g.ClasspathDeps)
		for _, id := range g.DependsOnModules {
			out = appendUnique(out, strings.TrimPrefix(id, ":"))
		}
	}
	return out
}

func BoolVal(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

// FindRoot walks up from startDir looking for the root smie.toml.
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
	md, err := toml.DecodeFile(rootFile, &ws)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", rootFile, err)
	}
	if err := checkUndecoded(rootFile, md); err != nil {
		return nil, err
	}

	// Merge optional gitignored smie.local.toml [overrides]
	overrides := make(map[string]string, len(ws.Overrides))
	for k, v := range ws.Overrides {
		overrides[k] = v
	}
	localFile := filepath.Join(absRoot, "smie.local.toml")
	if _, err := os.Stat(localFile); err == nil {
		var localCfg struct {
			Overrides map[string]string `toml:"overrides"`
		}
		lmd, lerr := toml.DecodeFile(localFile, &localCfg)
		if lerr != nil {
			return nil, fmt.Errorf("parse %s: %w", localFile, lerr)
		}
		if err := checkUndecoded(localFile, lmd); err != nil {
			return nil, err
		}
		for k, v := range localCfg.Overrides {
			overrides[k] = v
		}
	}

	kotlinVer := ws.Workspace.Kotlin
	if kotlinVer == "" {
		kotlinVer = DefaultKotlinVersion
	}
	kspVer := ws.Workspace.KSP
	if kspVer == "" {
		kspVer = DefaultKSPVersion
	}
	junitVer := ws.Workspace.JUnit
	if junitVer == "" {
		junitVer = junitVersion(ws.Dependencies, ws.BOMs)
	}
	repos := ws.Workspace.Repositories
	if len(repos) == 0 {
		repos = []string{DefaultMavenRepo}
	}
	wsName := ws.Workspace.Name
	if wsName == "" {
		wsName = filepath.Base(absRoot)
	}
	wsGroup := ws.Workspace.Group
	if wsGroup == "" {
		wsGroup = wsName
	}
	wsVersion := ws.Workspace.Version
	if wsVersion == "" {
		wsVersion = "0.0.1-SNAPSHOT"
	}

	boms := make([]string, 0, len(ws.BOMs)+1)
	seenBom := make(map[string]bool)
	for _, coord := range ws.BOMs {
		if !seenBom[coord] {
			seenBom[coord] = true
			boms = append(boms, coord)
		}
	}
	if ws.Workspace.SpringBoot != "" {
		sbBom := "org.springframework.boot:spring-boot-dependencies:" + ws.Workspace.SpringBoot
		if !seenBom[sbBom] {
			boms = append(boms, sbBom)
		}
	}
	sort.Strings(boms)

	proj := &Project{
		RootDir:      absRoot,
		Name:         wsName,
		Group:        wsGroup,
		Version:      wsVersion,
		Kotlin:       kotlinVer,
		KSP:          kspVer,
		SpringBoot:   ws.Workspace.SpringBoot,
		Vev:          ws.Workspace.Vev,
		Thim:         ws.Workspace.Thim,
		Riss:         ws.Workspace.Riss,
		Pgway:        ws.Workspace.Pgway,
		JVM:          JVMTarget,
		JUnit:        junitVer,
		Repositories: repos,
		BOMs:         boms,
		Dependencies: ws.Dependencies,
		Overrides:    overrides,
		Publish:      ws.Publish,
		Modules:      make(map[string]*Module),
		Checks:       ws.Checks,
	}

	// Smie runs the checks inside these libraries, which older versions do not have.
	for name, version := range map[string]string{"vev": proj.Vev, "thim": proj.Thim, "riss": proj.Riss, "pgway": proj.Pgway} {
		major, _, _ := strings.Cut(version, ".")
		if n, err := strconv.Atoi(major); err == nil && n < oldestLibrary {
			return nil, fmt.Errorf("%s %s is too old for this Smie, set %s = \"%d.0.0\" or newer in smie.toml", name, version, name, oldestLibrary)
		}
	}

	// Single-module workspace
	if len(ws.Workspace.Modules) == 0 {
		mc := ModuleConfig{
			Name:                 ws.Name,
			Type:                 ws.Type,
			Main:                 ws.Main,
			KotlinOnly:           ws.KotlinOnly,
			NoDefaultDeps:        ws.NoDefaultDeps,
			Deps:                 ws.Deps,
			APIDeps:              ws.APIDeps,
			CompileOnlyDeps:      ws.CompileOnlyDeps,
			RuntimeOnlyDeps:      ws.RuntimeOnlyDeps,
			TestDeps:             ws.TestDeps,
			TestRuntimeOnlyDeps:  ws.TestRuntimeOnlyDeps,
			AnnotationProcessors: ws.AnnotationProcessors,
			Exclude:              ws.Exclude,
			Plugins:              ws.Plugins,
			KotlinArgs:           ws.KotlinArgs,
			JavacArgs:            ws.JavacArgs,
			TestJVMArgs:          ws.TestJVMArgs,
			SrcDirs:              ws.SrcDirs,
			ResourceDirs:         ws.ResourceDirs,
			ResourceExcludes:     ws.ResourceExcludes,
			ResourcePaths:        ws.ResourcePaths,
			TestSrcDirs:          ws.TestSrcDirs,
			TestResourceDirs:     ws.TestResourceDirs,
			TestInputs:           ws.TestInputs,
			TestRuns:             ws.TestRuns,
			Vev:                  ws.Vev,
			Thim:                 ws.Thim,
			Riss:                 ws.Riss,
			Pgway:                ws.Pgway,
			KSP:                  ws.KSP,
			SpringBoot:           ws.SpringBoot,
			Dev:                  ws.Dev,
			Publish:              ws.Publish,
			Generators:           ws.Generators,
			Checks:               ws.Checks,
		}
		if mc.Name == "" {
			mc.Name = wsName
		}
		mod, err := buildModule(mc.Name, absRoot, ".", mc, &ws, proj)
		if err != nil {
			return nil, err
		}
		mod.Published = ws.Publish != nil
		proj.Modules[mod.ID] = mod
		proj.ModuleOrder = []string{mod.ID}
		return proj, nil
	}

	// Multi-module workspace
	seen := make(map[string]bool)
	for _, pattern := range ws.Workspace.Modules {
		cleanID := strings.TrimPrefix(pattern, ":")
		if customRel, ok := ws.Workspace.ModuleDirs[cleanID]; ok {
			modDir := filepath.Join(absRoot, filepath.FromSlash(customRel))
			info, err := os.Stat(modDir)
			if err != nil || !info.IsDir() {
				return nil, fmt.Errorf("module directory %q for %q does not exist", modDir, cleanID)
			}
			if seen[cleanID] {
				continue
			}
			seen[cleanID] = true
			mc, err := loadModuleConfig(modDir)
			if err != nil {
				return nil, err
			}
			mod, err := buildModule(cleanID, modDir, customRel, mc, &ws, proj)
			if err != nil {
				return nil, err
			}
			proj.Modules[mod.ID] = mod
			proj.ModuleOrder = append(proj.ModuleOrder, mod.ID)
			continue
		}

		relPattern := strings.ReplaceAll(cleanID, ":", string(filepath.Separator))
		absPattern := filepath.Join(absRoot, relPattern)
		matches, err := filepath.Glob(absPattern)
		if err != nil {
			return nil, fmt.Errorf("invalid module glob %q: %w", pattern, err)
		}
		if len(matches) == 0 {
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
				mmd, err := toml.DecodeFile(modFile, &mc)
				if err != nil {
					return nil, fmt.Errorf("parse %s: %w", modFile, err)
				}
				if err := checkUndecoded(modFile, mmd); err != nil {
					return nil, err
				}
			}
			mod, err := buildModule(modID, modDir, relDir, mc, &ws, proj)
			if err != nil {
				return nil, err
			}
			proj.Modules[mod.ID] = mod
			proj.ModuleOrder = append(proj.ModuleOrder, mod.ID)
		}
	}
	sort.Strings(proj.ModuleOrder)

	if proj.Publish != nil {
		for _, id := range proj.Publish.Modules {
			m, ok := proj.Modules[strings.TrimPrefix(id, ":")]
			if !ok {
				return nil, fmt.Errorf("[publish] names unknown module %q", id)
			}
			m.Published = true
		}
	}

	// Validate internal project dependencies
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		if m.Type == "spring-boot" {
			// Spring reads parameter names at run time.
			m.KotlinArgs = withArg(m.KotlinArgs, "-java-parameters")
			m.JavacArgs = withArg(m.JavacArgs, "-parameters")
		}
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
		for _, dep := range m.RuntimeProjectDeps {
			if _, ok := proj.Modules[dep]; !ok {
				return nil, fmt.Errorf("module %q runtime_only references unknown module %q", id, dep)
			}
		}
		for _, dep := range m.ToolModules() {
			if _, ok := proj.Modules[dep]; !ok {
				return nil, fmt.Errorf("module %q uses unknown module %q as a tool", id, dep)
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

func checkUndecoded(path string, md toml.MetaData) error {
	undecoded := md.Undecoded()
	if len(undecoded) == 0 {
		return nil
	}
	names := make([]string, len(undecoded))
	for i, k := range undecoded {
		names[i] = k.String()
	}
	sort.Strings(names)
	return fmt.Errorf("parse %s: unknown configuration key(s): %s", path, strings.Join(names, ", "))
}

func loadModuleConfig(modDir string) (ModuleConfig, error) {
	var mc ModuleConfig
	modFile := filepath.Join(modDir, "smie.toml")
	if _, err := os.Stat(modFile); err == nil {
		md, err := toml.DecodeFile(modFile, &mc)
		if err != nil {
			return mc, fmt.Errorf("parse %s: %w", modFile, err)
		}
		if err := checkUndecoded(modFile, md); err != nil {
			return mc, err
		}
	}
	return mc, nil
}

func buildModule(id, dir, relDir string, mc ModuleConfig, ws *WorkspaceConfig, proj *Project) (*Module, error) {
	modType := mc.Type
	if modType == "" {
		if mc.SpringBoot != nil && mc.SpringBoot.Enabled {
			modType = "spring-boot"
		} else if mc.Main != "" {
			modType = "app"
		} else {
			modType = "library"
		}
	}

	mainCls := mc.Main
	if mainCls == "" && mc.SpringBoot != nil && mc.SpringBoot.Main != "" {
		mainCls = mc.SpringBoot.Main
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

	plugins := mc.Plugins
	if !mc.KotlinOnly {
		plugins = mergeUnique(ws.Defaults.Plugins, mc.Plugins)
	}
	javacArgs := mc.JavacArgs
	if !mc.KotlinOnly {
		javacArgs = mergeUnique(ws.Defaults.JavacArgs, mc.JavacArgs)
	}

	m := &Module{
		ID:               id,
		Dir:              dir,
		RelDir:           relDir,
		Type:             modType,
		Main:             mainCls,
		LaunchMain:       mainCls,
		KotlinOnly:       mc.KotlinOnly,
		Plugins:          plugins,
		KotlinArgs:       mergeUnique(ws.Defaults.KotlinArgs, mc.KotlinArgs),
		JavacArgs:        javacArgs,
		TestJVMArgs:      mergeUnique(ws.Defaults.TestJVMArgs, mc.TestJVMArgs),
		TestWorkingDir:   ws.Defaults.TestWorkingDir,
		SrcDirs:          srcDirs,
		ResourceDirs:     resDirs,
		ResourceExcludes: mc.ResourceExcludes,
		ResourcePaths:    mc.ResourcePaths,
		TestSrcDirs:      testSrcDirs,
		TestResourceDirs: testResDirs,
		TestInputs:       mc.TestInputs,
		TestRuns:         mc.TestRuns,
		Exclude:          make(map[string]bool),
		RuntimeExclude:   make(map[string]bool),
		Vev:              mc.Vev,
		Thim:             mc.Thim,
		Riss:             mc.Riss,
		Pgway:            mc.Pgway,
		KSP:              mc.KSP,
		SpringBoot:       mc.SpringBoot,
		Dev:              mc.Dev,
		Publish:          mc.Publish,
		Generators:       mc.Generators,
		Checks:           mc.Checks,
	}

	for _, ex := range ws.Defaults.Exclude {
		m.Exclude[ex] = true
	}
	for _, ex := range mc.Exclude {
		m.Exclude[ex] = true
	}
	if mc.SpringBoot != nil {
		for _, ex := range mc.SpringBoot.RuntimeExcludes {
			m.RuntimeExclude[ex] = true
		}
	}

	classifyDep := func(raw string, projOut, mavenOut *[]string) error {
		if depID, ok := strings.CutPrefix(raw, ":"); ok {
			if projOut == nil {
				return fmt.Errorf("module %q: %q is a module, which only deps, api_deps, runtime_only, test_deps and annotation_processors accept", id, raw)
			}
			*projOut = appendUnique(*projOut, depID)
			return nil
		}
		coord, ok := raw, strings.Contains(raw, ":")
		if !ok {
			coord, ok = ws.Dependencies[raw]
		}
		if ok {
			// Kotlin's own libraries follow the compiler, also when a BOM manages an older version.
			if strings.HasPrefix(coord, "org.jetbrains.kotlin:") && strings.Count(coord, ":") == 1 {
				coord += ":" + proj.Kotlin
			}
			*mavenOut = appendUnique(*mavenOut, coord)
			return nil
		}
		return fmt.Errorf("module %q: unknown dependency alias %q (not in [dependencies] and not :module or group:artifact)", id, raw)
	}

	// Default dependencies (unless kotlin_only or no_default_deps)
	if !mc.KotlinOnly && !mc.NoDefaultDeps {
		for _, d := range ws.Defaults.Deps {
			if err := classifyDep(d, &m.ProjectDeps, &m.MavenDeps); err != nil {
				return nil, err
			}
		}
		for _, d := range ws.Defaults.APIDeps {
			if err := classifyDep(d, &m.ProjectAPIDeps, &m.MavenAPIDeps); err != nil {
				return nil, err
			}
			if err := classifyDep(d, &m.ProjectDeps, &m.MavenDeps); err != nil {
				return nil, err
			}
		}
		for _, d := range ws.Defaults.CompileOnlyDeps {
			if err := classifyDep(d, nil, &m.CompileOnlyMaven); err != nil {
				return nil, err
			}
		}
		for _, d := range ws.Defaults.RuntimeOnlyDeps {
			if err := classifyDep(d, &m.RuntimeProjectDeps, &m.RuntimeOnlyMaven); err != nil {
				return nil, err
			}
		}
		for _, d := range ws.Defaults.AnnotationProcessors {
			if err := classifyDep(d, nil, &m.AnnotationProcessors); err != nil {
				return nil, err
			}
		}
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
		if err := classifyDep(d, &m.ProjectDeps, &m.MavenDeps); err != nil {
			return nil, err
		}
	}
	for _, d := range mc.CompileOnlyDeps {
		if err := classifyDep(d, nil, &m.CompileOnlyMaven); err != nil {
			return nil, err
		}
	}
	for _, d := range mc.RuntimeOnlyDeps {
		if err := classifyDep(d, &m.RuntimeProjectDeps, &m.RuntimeOnlyMaven); err != nil {
			return nil, err
		}
	}
	for _, d := range mc.AnnotationProcessors {
		if strings.HasPrefix(d, ":") {
			m.AnnotationProcessors = appendUnique(m.AnnotationProcessors, d)
		} else if err := classifyDep(d, nil, &m.AnnotationProcessors); err != nil {
			return nil, err
		}
	}
	for _, d := range append(append([]string{}, ws.Defaults.TestDeps...), mc.TestDeps...) {
		if err := classifyDep(d, &m.TestProjectDeps, &m.TestMavenDeps); err != nil {
			return nil, err
		}
	}
	for _, d := range append(append([]string{}, ws.Defaults.TestRuntimeOnlyDeps...), mc.TestRuntimeOnlyDeps...) {
		if err := classifyDep(d, nil, &m.TestRuntimeOnlyMaven); err != nil {
			return nil, err
		}
	}

	if m.Dev != nil {
		for _, d := range m.Dev.Deps {
			if err := classifyDep(d, nil, &m.DevMaven); err != nil {
				return nil, err
			}
		}
	}

	// Normalize Vev defaults + automatic runtime dependency
	if m.Vev != nil && (m.Vev.Enabled || m.Vev.VerifyTableUsage || m.Vev.VerifyCallGraph) {
		if m.Vev.Migrations == "" {
			if ws.Defaults.VevMigrations != "" {
				m.Vev.Migrations = ws.Defaults.VevMigrations
			} else {
				m.Vev.Migrations = "src/main/resources/db/migration"
			}
		}
		if len(m.Vev.CallGraphPackages) == 0 {
			m.Vev.CallGraphPackages = ws.Defaults.VevCallGraphPackages
		}
		if len(m.Vev.TenantBinders) == 0 {
			m.Vev.TenantBinders = ws.Defaults.VevTenantBinders
		}
	}
	if m.Vev != nil && m.Vev.Enabled {
		if m.Vev.ClassName == "" {
			m.Vev.ClassName = "Queries"
		}
		if m.Vev.Queries == "" {
			m.Vev.Queries = "src/main/sql"
		}
		if m.Vev.Package == "" && ws.Defaults.VevPackagePrefix != "" {
			m.Vev.Package = ws.Defaults.VevPackagePrefix + strings.ReplaceAll(strings.ReplaceAll(id, "-", ""), ":", ".")
		}
		if proj.Vev != "" {
			m.MavenDeps = appendUnique(m.MavenDeps, "no.beint.vev:runtime:"+proj.Vev)
		}
	}

	// Normalize Thim defaults + automatic runtime/spring dependencies
	if m.Thim != nil && m.Thim.Enabled {
		if m.Thim.Templates == "" {
			m.Thim.Templates = "src/main/resources/templates"
		}
		if m.Thim.Messages == "" {
			m.Thim.Messages = "src/main/resources/i18n"
		}
		if m.Thim.DefaultLocale == "" {
			m.Thim.DefaultLocale = "en"
		}
		if m.Thim.RegistryName == "" {
			m.Thim.RegistryName = "ThimTemplates"
		}
		if m.Thim.GeneratedPackage == "" {
			m.Thim.GeneratedPackage = DefaultGeneratedPackage(proj.Group, id, "thim")
		}
		if len(m.Thim.ModelPackages) == 0 {
			m.Thim.ModelPackages = []string{proj.Group + ".page"}
		}
		if m.Thim.MessagesName == "" {
			base := strings.TrimSuffix(m.Thim.RegistryName, "Templates")
			m.Thim.MessagesName = base + "Messages"
		}
		if m.Thim.RoutesName == "" {
			base := strings.TrimSuffix(m.Thim.RegistryName, "Templates")
			m.Thim.RoutesName = base + "Routes"
		}
		if len(m.Thim.ForbiddenModelAnnotations) == 0 {
			m.Thim.ForbiddenModelAnnotations = []string{
				"jakarta.persistence.Entity", "jakarta.persistence.Embeddable", "jakarta.persistence.MappedSuperclass",
				"javax.persistence.Entity", "javax.persistence.Embeddable", "javax.persistence.MappedSuperclass",
			}
		}
		if m.Thim.CSS == "" {
			m.Thim.CSS = "src/main/resources/static"
		}
		if len(m.Thim.IgnoredCSSVariablePrefixes) == 0 {
			m.Thim.IgnoredCSSVariablePrefixes = []string{"--wa-", "--sl-", "--adyen-", "--tw-", "--bs-"}
		}
		if proj.Thim != "" {
			m.MavenDeps = appendUnique(m.MavenDeps, "no.beint.thim:runtime:"+proj.Thim)
			if m.Type == "spring-boot" {
				m.MavenDeps = appendUnique(m.MavenDeps, "no.beint.thim:spring:"+proj.Thim)
			}
		}
	}

	// Normalize Riss defaults + automatic runtime/spring dependencies
	if m.Riss != nil && m.Riss.Enabled {
		if m.Riss.GeneratedPackage == "" {
			m.Riss.GeneratedPackage = DefaultGeneratedPackage(proj.Group, id, "riss")
		}
		if m.Riss.RegistryName == "" {
			m.Riss.RegistryName = "RissSpec"
		}
		if m.Riss.ValidatorRegistryName == "" {
			m.Riss.ValidatorRegistryName = "RissValidators"
		}
		if m.Riss.SpecName == "" {
			m.Riss.SpecName = "api"
		}
		if m.Riss.Version == "" {
			m.Riss.Version = "1"
		}
		if len(m.Riss.LintAuthorizationAnns) == 0 {
			m.Riss.LintAuthorizationAnns = []string{"org.springframework.security.access.prepost.PreAuthorize"}
		}
		if proj.Riss != "" {
			if BoolVal(m.Riss.Catalog, true) {
				m.MavenDeps = appendUnique(m.MavenDeps, "no.beint.riss:spring:"+proj.Riss)
			} else {
				m.MavenDeps = appendUnique(m.MavenDeps, "no.beint.riss:runtime:"+proj.Riss)
			}
		}
	}

	// Normalize Pgway defaults
	if m.Pgway != nil && m.Pgway.Enabled {
		if m.Pgway.Migrations == "" {
			m.Pgway.Migrations = "src/main/resources/db/migration"
		}
		if m.Pgway.Schema == "" {
			m.Pgway.Schema = "public"
		}
	}

	return m, nil
}

// DefaultGeneratedPackage matches RissPlugin/ThimPlugin's exact Java-identifier package naming.
func DefaultGeneratedPackage(group, moduleID, tool string) string {
	var parts []string
	if group != "" {
		parts = append(parts, group)
	}
	for _, seg := range strings.Split(strings.ReplaceAll(moduleID, ":", "."), ".") {
		if seg == "" {
			continue
		}
		parts = append(parts, toJavaIdent(seg))
	}
	parts = append(parts, tool, "generated")
	return strings.Join(parts, ".")
}

func toJavaIdent(s string) string {
	var sb strings.Builder
	for i, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			if i == 0 && r >= '0' && r <= '9' {
				sb.WriteByte('_')
			}
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	res := sb.String()
	if res == "" {
		return "_"
	}
	return res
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

// junitVersion returns the version of JUnit the workspace's tests are written against, so the launcher matches it.
func junitVersion(deps, boms map[string]string) string {
	for _, m := range []map[string]string{boms, deps} {
		for _, c := range m {
			parts := strings.Split(c, ":")
			if len(parts) != 3 || (parts[0] != "org.junit" && parts[0] != "org.junit.jupiter") {
				continue
			}
			// The platform was numbered 1.x next to Jupiter 5.x. They have shared a version since 6.0.
			if minor, ok := strings.CutPrefix(parts[2], "5."); ok {
				return "1." + minor
			}
			return parts[2]
		}
	}
	return DefaultJUnitVersion
}

func withArg(args []string, arg string) []string {
	if slices.Contains(args, arg) {
		return args
	}
	return append(slices.Clone(args), arg)
}

// Path returns the absolute form of a path in a module's smie.toml. "$ROOT/" starts at the workspace. Anything else is
// looked up in the module first and then in the workspace.
func (p *Project) Path(m *Module, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	if rest, ok := strings.CutPrefix(path, "$ROOT/"); ok {
		return filepath.Join(p.RootDir, rest)
	}
	inModule, inRoot := filepath.Join(m.Dir, path), filepath.Join(p.RootDir, path)
	if _, err := os.Stat(inModule); err != nil {
		if _, err := os.Stat(inRoot); err == nil {
			return inRoot
		}
	}
	return inModule
}
