// Package ide writes IntelliJ IDEA project files, so the IDE sees the same modules, libraries and generated sources as
// the build. The IDE only edits and navigates; building, testing and running stay with Smie.
package ide

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
)

const header = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"

// moduleDir and libraryPrefix mark the files that belong to Smie, which replaces them on every run.
const (
	moduleDir     = "smie"
	libraryPrefix = "Smie__"
)

// WriteIdea writes .idea for a finished build, which generated the sources and downloaded the libraries.
func WriteIdea(proj *config.Project, build *graph.BuildResult) error {
	w := &writer{
		proj: proj, build: build, idea: filepath.Join(proj.RootDir, ".idea"),
		moduleOf: map[string]string{}, libraryOf: map[string]string{}, libraries: map[string]string{}, claimed: map[string]bool{},
	}
	for id, res := range build.Modules {
		w.moduleOf[res.JarPath], w.moduleOf[res.CachedJarPath] = id, id
	}
	for _, node := range build.Deps.Nodes {
		for classifier, jar := range node.Jars {
			w.libraryOf[jar.Path] = node.Coord.String()
			if classifier != "" {
				w.libraryOf[jar.Path] = node.Coord.GA() + ":jar:" + classifier + ":" + node.Coord.Version
			}
		}
	}

	files := map[string]string{}
	names := []string{w.rootName()}
	files[w.imlPath(names[0])] = w.rootModule()
	for _, id := range proj.ModuleOrder {
		text, err := w.module(proj.Modules[id])
		if err != nil {
			return err
		}
		name := w.name(id)
		names = append(names, name)
		files[w.imlPath(name)] = text
	}
	for name, text := range w.libraries {
		files[filepath.Join(w.idea, "libraries", libraryPrefix+regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(name, "_")+".xml")] = text
	}
	files[filepath.Join(w.idea, "modules.xml")] = modulesXML(names)

	if err := os.RemoveAll(filepath.Join(w.idea, "modules", moduleDir)); err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(w.idea, "libraries", libraryPrefix+"*.xml"))
	for _, f := range old {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	for path, text := range files {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
			return err
		}
	}
	return errors.Join(
		setComponent(filepath.Join(w.idea, "misc.xml"), "ProjectRootManager", w.jdk),
		setComponent(filepath.Join(w.idea, "kotlinc.xml"), "Kotlin2JvmCompilerArguments", func(string) string {
			return "  <component name=\"Kotlin2JvmCompilerArguments\">\n    <option name=\"jvmTarget\" value=\"" + config.JVMTarget + "\" />\n  </component>\n"
		}),
		setComponent(filepath.Join(w.idea, "kotlinc.xml"), "KotlinCompilerSettings", func(string) string {
			return "  <component name=\"KotlinCompilerSettings\">\n    <option name=\"additionalArguments\" value=\"" + esc(strings.Join(w.kotlinArgs(), " ")) + "\" />\n  </component>\n"
		}),
	)
}

type writer struct {
	proj      *config.Project
	build     *graph.BuildResult
	idea      string
	moduleOf  map[string]string // JAR -> module
	libraryOf map[string]string // JAR -> coordinate
	libraries map[string]string // coordinate -> XML
	claimed   map[string]bool   // source directories, which IntelliJ allows in one module only
}

func (w *writer) rootName() string { return w.proj.Name + "-workspace" }

func (w *writer) name(id string) string { return strings.ReplaceAll(id, ":", ".") }

func (w *writer) imlPath(name string) string {
	return filepath.Join(w.idea, "modules", moduleDir, name+".iml")
}

// url writes a path relative to the module file when it is in the workspace.
func (w *writer) url(path string) string {
	if rel, err := filepath.Rel(w.proj.RootDir, path); err == nil && filepath.IsLocal(rel) {
		return "file://$MODULE_DIR$/../../../" + esc(filepath.ToSlash(rel))
	}
	return "file://" + esc(filepath.ToSlash(path))
}

// rootModule shows the files outside the modules, without the build's own output.
func (w *writer) rootModule() string {
	var b strings.Builder
	b.WriteString("    <content url=\"" + strings.TrimSuffix(w.url(w.proj.RootDir), "/.") + "\">\n")
	for _, dir := range []string{".smie", ".gradle", "build"} {
		b.WriteString("      <excludeFolder url=\"" + w.url(filepath.Join(w.proj.RootDir, dir)) + "\" />\n")
	}
	b.WriteString("    </content>\n")
	return iml(b.String(), "")
}

func (w *writer) module(m *config.Module) (string, error) {
	type folder struct{ path, attrs string }
	inside, outside := []folder{}, []folder{}
	add := func(path, attrs string) {
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || w.claimed[path] {
			return
		}
		w.claimed[path] = true
		if rel, err := filepath.Rel(m.Dir, path); err == nil && filepath.IsLocal(rel) && !strings.HasPrefix(rel, ".smie") {
			inside = append(inside, folder{path, attrs})
		} else {
			outside = append(outside, folder{path, attrs})
		}
	}
	addAll := func(dirs []string, attrs string) {
		for _, d := range dirs {
			add(filepath.Join(m.Dir, d), attrs)
		}
	}
	addAll(m.SrcDirs, `isTestSource="false"`)
	addAll(m.ResourceDirs, `type="java-resource"`)
	addAll(m.TestSrcDirs, `isTestSource="true"`)
	addAll(m.TestResourceDirs, `type="java-test-resource"`)
	sources, resources := graph.GeneratedDirs(w.proj, m)
	for _, dir := range sources {
		add(dir, `isTestSource="false" generated="true"`)
	}
	for _, dir := range resources {
		add(dir, `type="java-resource" generated="true"`)
	}

	var content strings.Builder
	content.WriteString("    <content url=\"" + strings.TrimSuffix(w.url(m.Dir), "/.") + "\">\n")
	for _, f := range inside {
		content.WriteString("      <sourceFolder url=\"" + w.url(f.path) + "\" " + f.attrs + " />\n")
	}
	for _, dir := range []string{".smie", ".gradle", "build"} {
		content.WriteString("      <excludeFolder url=\"" + w.url(filepath.Join(m.Dir, dir)) + "\" />\n")
	}
	content.WriteString("    </content>\n")
	for _, f := range outside {
		content.WriteString("    <content url=\"" + w.url(f.path) + "\">\n      <sourceFolder url=\"" + w.url(f.path) + "\" " + f.attrs + " />\n    </content>\n")
	}

	entries, err := w.entries(m)
	return iml(content.String(), entries), err
}

// entries lists the full classpath of a module, so the IDE never has to work out transitive dependencies.
func (w *writer) entries(m *config.Module) (string, error) {
	var mu sync.Mutex
	in := map[string]map[string]bool{}
	var order []string
	for _, mode := range []string{"compile", "runtime", "test"} {
		in[mode] = map[string]bool{}
		jars, _, _, _, err := graph.ComputeClasspath(w.proj, m, w.build.Modules, &mu, w.build.Deps, mode)
		if err != nil {
			return "", err
		}
		for _, jar := range jars {
			entry := ""
			if id, ok := w.moduleOf[jar]; ok {
				if id == m.ID {
					continue
				}
				entry = `type="module" module-name="` + esc(w.name(id)) + `"`
			} else {
				entry = `type="library" name="` + esc(w.library(jar)) + `" level="project"`
			}
			if !in["compile"][entry] && !in["runtime"][entry] && !in["test"][entry] {
				order = append(order, entry)
			}
			in[mode][entry] = true
		}
	}
	var b strings.Builder
	for _, entry := range order {
		scope := "" // COMPILE
		switch compile, runtime := in["compile"][entry], in["runtime"][entry]; {
		case compile && !runtime:
			scope = ` scope="PROVIDED"`
		case runtime && !compile:
			scope = ` scope="RUNTIME"`
			if slices.ContainsFunc(m.TestProjectDeps, func(id string) bool { return strings.Contains(entry, `module-name="`+esc(w.name(id))+`"`) }) {
				scope = ` scope="TEST"`
			}
		case !compile && !runtime:
			scope = ` scope="TEST"`
		}
		b.WriteString("    <orderEntry " + entry + scope + " />\n")
	}
	return b.String(), nil
}

func (w *writer) library(jar string) string {
	coord, ok := w.libraryOf[jar]
	if !ok { // a local checkout from --override
		coord = filepath.Base(jar)
	}
	name := "Smie: " + coord
	if _, done := w.libraries[coord]; !done {
		var b strings.Builder
		b.WriteString("<component name=\"libraryTable\">\n  <library name=\"" + esc(name) + "\"")
		if ok { // lets the IDE download the sources
			b.WriteString(" type=\"repository\">\n    <properties include-transitive-deps=\"false\" maven-id=\"" + esc(coord) + "\" />\n")
		} else {
			b.WriteString(">\n")
		}
		b.WriteString("    <CLASSES>\n      <root url=\"jar://" + esc(userHome(jar)) + "!/\" />\n    </CLASSES>\n    <JAVADOC />\n    <SOURCES")
		if src := strings.TrimSuffix(jar, ".jar") + "-sources.jar"; fileExists(src) {
			b.WriteString(">\n      <root url=\"jar://" + esc(userHome(src)) + "!/\" />\n    </SOURCES>\n")
		} else {
			b.WriteString(" />\n")
		}
		b.WriteString("  </library>\n</component>\n")
		w.libraries[coord] = b.String()
	}
	return name
}

func userHome(path string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, path); err == nil && filepath.IsLocal(rel) {
			return "$USER_HOME$/" + filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(path)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// kotlinArgs returns the arguments every module with Kotlin arguments shares. IntelliJ keeps one set for the project.
func (w *writer) kotlinArgs() []string {
	var shared []string
	first := true
	for _, id := range w.proj.ModuleOrder {
		args := w.proj.Modules[id].KotlinArgs
		if len(args) == 0 {
			continue
		}
		if first {
			shared, first = slices.Clone(args), false
			continue
		}
		shared = slices.DeleteFunc(shared, func(a string) bool { return !slices.Contains(args, a) })
	}
	return shared
}

// jdk keeps the name of the JDK the developer chose in the IDE, which is theirs alone.
func (w *writer) jdk(old string) string {
	name := config.JVMTarget
	if m := regexp.MustCompile(`project-jdk-name="([^"]*)"`).FindStringSubmatch(old); m != nil {
		name = m[1]
	}
	level := "JDK_" + config.JVMTarget
	for _, m := range w.proj.Modules {
		if slices.Contains(m.JavacArgs, "--enable-preview") {
			level = "JDK_" + config.JVMTarget + "_PREVIEW"
		}
	}
	return "  <component name=\"ProjectRootManager\" version=\"2\" languageLevel=\"" + level + "\" default=\"true\" project-jdk-name=\"" + name + "\" project-jdk-type=\"JavaSDK\">\n    <output url=\"file://$PROJECT_DIR$/.smie/idea\" />\n  </component>\n"
}

// setComponent replaces one component of an IDE file and leaves the developer's other settings alone.
func setComponent(path, name string, make func(old string) string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		raw, err = []byte(header+"<project version=\"4\">\n</project>\n"), nil
	}
	if err != nil {
		return err
	}
	text := string(raw)
	re := regexp.MustCompile(`(?s)[ \t]*<component name="` + name + `"(?:[^>]*/>|.*?</component>)\n?`)
	old := re.FindString(text)
	text = strings.Replace(text, old, "", 1)
	end := strings.LastIndex(text, "</project>")
	if end < 0 {
		return fmt.Errorf("%s is not an IntelliJ project file", path)
	}
	text = strings.TrimRight(text[:end], " \t\n") + "\n" + make(old) + text[end:]
	return errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644))
}

func iml(content, entries string) string {
	return header + "<module type=\"JAVA_MODULE\" version=\"4\">\n  <component name=\"NewModuleRootManager\" inherit-compiler-output=\"true\">\n    <exclude-output />\n" +
		content + "    <orderEntry type=\"inheritedJdk\" />\n    <orderEntry type=\"sourceFolder\" forTests=\"false\" />\n" + entries + "  </component>\n</module>\n"
}

func modulesXML(names []string) string {
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(header + "<project version=\"4\">\n  <component name=\"ProjectModuleManager\">\n    <modules>\n")
	for _, n := range names {
		path := "$PROJECT_DIR$/.idea/modules/" + moduleDir + "/" + esc(n) + ".iml"
		b.WriteString("      <module fileurl=\"file://" + path + "\" filepath=\"" + path + "\" />\n")
	}
	b.WriteString("    </modules>\n  </component>\n</project>\n")
	return b.String()
}

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
