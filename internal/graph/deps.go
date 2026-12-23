package graph

import (
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
)

const (
	kspCoroutines     = "org.jetbrains.kotlinx:kotlinx-coroutines-core-jvm:1.11.0"
	postgresqlDriver  = "org.postgresql:postgresql"
	postgresqlDefault = postgresqlDriver + ":42.7.15"
)

// The functions below name the tool sets a workspace uses. Each one is resolved on its own and pinned in smie.lock.

func compilerTool(proj *config.Project) []string {
	return []string{
		"org.jetbrains.kotlin:kotlin-compiler-embeddable:" + proj.Kotlin,
		"org.jetbrains.kotlin:kotlin-build-tools-impl:" + proj.Kotlin,
	}
}

func JUnitTool(proj *config.Project) []string {
	return []string{"org.junit.platform:junit-platform-console-standalone:" + proj.JUnit}
}

func kspTool(proj *config.Project) []string {
	return []string{
		"com.google.devtools.ksp:symbol-processing-aa-embeddable:" + proj.KSP,
		"com.google.devtools.ksp:symbol-processing-common-deps:" + proj.KSP,
		"com.google.devtools.ksp:symbol-processing-api:" + proj.KSP,
		stdlib(proj),
		kspCoroutines,
	}
}

func VevTool(proj *config.Project) []string {
	return []string{"no.beint.vev:compiler:" + proj.Vev}
}

// PgwayTool pairs Pgway with the PostgreSQL driver the workspace itself uses.
func PgwayTool(proj *config.Project) []string {
	driver := postgresqlDefault
	for _, alias := range sortedKeys(proj.Dependencies) {
		if c := proj.Dependencies[alias]; c == postgresqlDriver || strings.HasPrefix(c, postgresqlDriver+":") {
			driver = c
		}
	}
	return []string{"no.beint.pgway:core:" + proj.Pgway, driver}
}

func bootLoaderTool(proj *config.Project) []string {
	return []string{"org.springframework.boot:spring-boot-loader-tools:" + proj.SpringBoot}
}

func processorTool(proj *config.Project, m *config.Module) []string {
	var roots []string
	if m.Thim != nil && m.Thim.Enabled && proj.Thim != "" {
		roots = append(roots, "no.beint.thim:compiler:"+proj.Thim)
	}
	if m.Riss != nil && m.Riss.Enabled && proj.Riss != "" {
		roots = append(roots, "no.beint.riss:compiler:"+proj.Riss)
	}
	if m.KSP != nil {
		for _, p := range m.KSP.Processors {
			roots = append(roots, proj.Coordinate(p))
		}
	}
	return roots
}

func stdlib(proj *config.Project) string {
	return "org.jetbrains.kotlin:kotlin-stdlib:" + proj.Kotlin
}

// WorkspaceRequest collects the dependencies of every module, main and test, plus all tools. It never depends on
// the requested targets, so building one module leaves smie.lock alone.
func WorkspaceRequest(proj *config.Project) maven.Request {
	req := maven.Request{Main: []string{stdlib(proj)}, BOMs: proj.BOMs}
	tool := func(roots []string) {
		if len(roots) > 0 {
			req.Tools = append(req.Tools, roots)
		}
	}
	tool(compilerTool(proj))
	tool(JUnitTool(proj))
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		for _, list := range [][]string{m.MavenDeps, m.MavenAPIDeps, m.CompileOnlyMaven, m.RuntimeOnlyMaven} {
			req.Main = append(req.Main, list...)
		}
		req.Test = append(append(req.Test, m.TestMavenDeps...), m.TestRuntimeOnlyMaven...)
		req.Test = append(req.Test, m.DevMaven...) // like test dependencies, these never decide what ships
		tool(m.AnnotationProcessors)
		for _, p := range m.Plugins {
			if coord, ok := PluginArtifactCoord(p, proj.Kotlin); ok {
				tool([]string{coord})
			}
		}
		if roots := processorTool(proj, m); len(roots) > 0 {
			tool(roots)
			tool(kspTool(proj))
		}
		if m.Vev != nil && (m.Vev.Enabled || m.Vev.VerifyTableUsage) && proj.Vev != "" {
			tool(VevTool(proj))
		}
		if m.Pgway != nil && m.Pgway.Enabled && proj.Pgway != "" {
			tool(PgwayTool(proj))
		}
		if m.Type == "spring-boot" && proj.SpringBoot != "" {
			tool(bootLoaderTool(proj))
		}
		for _, g := range m.Generators {
			tool(g.ToolRoots(proj))
		}
	}
	req.Main, req.Test = uniqueSorted(req.Main), uniqueSorted(req.Test)
	return req
}

// CompilerClasspath returns the JARs the worker loads the Kotlin compiler from.
func CompilerClasspath(proj *config.Project, deps *maven.Resolution) ([]string, error) {
	cp, _, err := toolClasspath(deps, compilerTool(proj))
	return cp, err
}

// toolClasspath returns a tool's JARs and a fingerprint of their contents.
func toolClasspath(deps *maven.Resolution, roots []string) ([]string, string, error) {
	arts, err := deps.ToolClasspath(roots...)
	if err != nil {
		return nil, "", err
	}
	return artifactPaths(arts), artifactsKey(arts), nil
}

func artifactPaths(arts []*maven.Artifact) []string {
	out := make([]string, len(arts))
	for i, a := range arts {
		out[i] = a.Path
	}
	return out
}

func artifactsKey(arts []*maven.Artifact) string {
	parts := make([]string, len(arts))
	for i, a := range arts {
		parts[i] = a.Coord.String() + "=" + a.SHA256
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

// CompilerInputs are the arguments and processors of a module's Kotlin and Java compilation, plus their fingerprint.
type CompilerInputs struct {
	KotlinArgs   []string
	ProcessorCp  []string
	ProcessorKey string
	PluginKey    string
}

func ModuleCompilerInputs(proj *config.Project, m *config.Module, deps *maven.Resolution) (CompilerInputs, error) {
	in := CompilerInputs{KotlinArgs: append([]string{}, m.KotlinArgs...)}
	for _, p := range m.Plugins {
		coord, ok := PluginArtifactCoord(p, proj.Kotlin)
		if !ok {
			return in, errorf("module %s: unknown Kotlin compiler plugin %q", m.ID, p)
		}
		arts, err := deps.ToolClasspath(coord)
		if err != nil {
			return in, err
		}
		in.KotlinArgs = append(in.KotlinArgs, "-Xplugin="+arts[0].Path)
		in.PluginKey += p + "=" + arts[0].SHA256 + ";"
		if p == "spring" {
			in.KotlinArgs = append(in.KotlinArgs, "-P", "plugin:org.jetbrains.kotlin.allopen:preset=spring")
		}
	}
	if len(m.AnnotationProcessors) > 0 {
		var err error
		if in.ProcessorCp, in.ProcessorKey, err = toolClasspath(deps, m.AnnotationProcessors); err != nil {
			return in, err
		}
	}
	return in, nil
}

// KotlinModuleName matches the names Gradle gives modules, which end up in metadata and in mangled internal names.
func KotlinModuleName(proj *config.Project, m *config.Module) string {
	group, name := proj.Group, m.ID
	if i := strings.LastIndexByte(m.ID, ':'); i >= 0 {
		group, name = group+"."+strings.ReplaceAll(m.ID[:i], ":", "."), m.ID[i+1:]
	}
	return group + ":" + name
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
