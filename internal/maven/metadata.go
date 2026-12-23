package maven

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// dependency is one outgoing edge of a module, whichever metadata format it came from.
type dependency struct {
	Group, Artifact, Version string
	Classifier               string
	Compile, Runtime         bool
	NoJar                    bool // type "pom": contributes its dependencies only
	Exclude                  []string
}

func (d dependency) GA() string { return d.Group + ":" + d.Artifact }

// moduleMeta is the resolved metadata of one group:artifact:version.
type moduleMeta struct {
	HasJar      bool
	JarFile     string // set only when it differs from <artifact>-<version>.jar
	Deps        []dependency
	Constraints []Coord // versions this module asks for if the module is in the graph anyway
	Platforms   []Coord // BOMs whose managed versions apply as constraints
}

// ---------------------------------------------------------------------------------------------------------------
// Maven POM

type managedDep struct {
	Version, Scope string
	Optional       bool
	Exclude        []string
}

type pomModel struct {
	raw     xmlPOM // merged with parents, not interpolated
	props   map[string]string
	managed map[string]managedDep
}

const gradleMetadataMarker = "do_not_remove: published-with-gradle-metadata"

func (r *Resolver) loadRawPOM(c Coord, depth int) (*xmlPOM, bool, error) {
	if depth > 16 {
		return nil, false, fmt.Errorf("parent POM chain of %s is too deep", c)
	}
	path, _, err := r.ensureFile(c, c.fileName("", "pom"))
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var pom xmlPOM
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = latin1Reader
	if err := dec.Decode(&pom); err != nil {
		return nil, false, fmt.Errorf("parse POM %s: %w", c, err)
	}
	if pom.Properties.Entries == nil {
		pom.Properties.Entries = map[string]string{}
	}
	hasGradleMetadata := bytes.Contains(data, []byte(gradleMetadataMarker))
	if pom.Parent == nil {
		return &pom, hasGradleMetadata, nil
	}
	pc := Coord{Group: strings.TrimSpace(pom.Parent.GroupID), Artifact: strings.TrimSpace(pom.Parent.ArtifactID), Version: strings.TrimSpace(pom.Parent.Version)}
	parent, _, err := r.loadRawPOM(pc, depth+1)
	if err != nil {
		return nil, false, fmt.Errorf("parent of %s: %w", c, err)
	}
	if pom.GroupID == "" {
		pom.GroupID = pc.Group
	}
	if pom.Version == "" {
		pom.Version = pc.Version
	}
	// Maven merges the raw models first and interpolates afterwards, so a property the child overrides also
	// changes versions that are declared in the parent.
	for k, v := range parent.Properties.Entries {
		if _, ok := pom.Properties.Entries[k]; !ok {
			pom.Properties.Entries[k] = v
		}
	}
	pom.DependencyManagement = append(append([]xmlDependency{}, pom.DependencyManagement...), parent.DependencyManagement...)
	own := map[string]bool{}
	for _, d := range pom.Dependencies {
		own[d.key()] = true
	}
	for _, d := range parent.Dependencies {
		if !own[d.key()] {
			pom.Dependencies = append(pom.Dependencies, d)
		}
	}
	return &pom, hasGradleMetadata, nil
}

func (r *Resolver) loadPOM(c Coord, depth int) (*pomModel, bool, error) {
	if depth > 16 {
		return nil, false, fmt.Errorf("BOM import chain of %s is too deep", c)
	}
	raw, gmm, err := r.loadRawPOM(c, 0)
	if err != nil {
		return nil, false, err
	}
	props := raw.Properties.Entries
	for _, prefix := range []string{"project.", "pom.", ""} {
		props[prefix+"groupId"] = raw.GroupID
		props[prefix+"artifactId"] = raw.ArtifactID
		props[prefix+"version"] = raw.Version
	}
	if raw.Parent != nil {
		for _, prefix := range []string{"project.parent.", "parent."} {
			props[prefix+"groupId"] = raw.Parent.GroupID
			props[prefix+"version"] = raw.Parent.Version
		}
	}
	m := &pomModel{raw: *raw, props: props, managed: map[string]managedDep{}}
	var imports []Coord
	for _, d := range raw.DependencyManagement {
		d = d.interpolate(props)
		if d.Scope == "import" {
			imports = append(imports, Coord{Group: d.GroupID, Artifact: d.ArtifactID, Version: normalizeVersion(d.Version)})
			continue
		}
		// Entries for classifiers and test jars manage those files only.
		if d.Classifier != "" || (d.Type != "" && d.Type != "jar" && d.Type != "pom" && d.Type != "bundle") {
			continue
		}
		ga := d.GroupID + ":" + d.ArtifactID
		if _, ok := m.managed[ga]; !ok {
			m.managed[ga] = managedDep{Version: normalizeVersion(d.Version), Scope: d.Scope, Optional: d.Optional == "true", Exclude: d.exclusions()}
		}
	}
	for _, bc := range imports {
		bom, _, err := r.loadPOM(bc, depth+1)
		if err != nil {
			return nil, false, fmt.Errorf("BOM imported by %s: %w", c, err)
		}
		for ga, md := range bom.managed {
			if _, ok := m.managed[ga]; !ok {
				m.managed[ga] = md
			}
		}
	}
	return m, gmm, nil
}

func (m *pomModel) meta() *moduleMeta {
	out := &moduleMeta{HasJar: strings.TrimSpace(m.raw.Packaging) != "pom"}
	if rel := m.raw.Relocation; rel != nil {
		target := dependency{Group: m.raw.GroupID, Artifact: m.raw.ArtifactID, Version: m.raw.Version, Compile: true, Runtime: true}
		if v := interpolate(strings.TrimSpace(rel.GroupID), m.props); v != "" {
			target.Group = v
		}
		if v := interpolate(strings.TrimSpace(rel.ArtifactID), m.props); v != "" {
			target.Artifact = v
		}
		if v := interpolate(strings.TrimSpace(rel.Version), m.props); v != "" {
			target.Version = v
		}
		return &moduleMeta{Deps: []dependency{target}}
	}
	for _, d := range m.raw.Dependencies {
		d = d.interpolate(m.props)
		managed := m.managed[d.GroupID+":"+d.ArtifactID]
		if d.Version == "" {
			d.Version = managed.Version
		}
		if d.Scope == "" {
			d.Scope = managed.Scope
		}
		if d.Optional == "true" || (d.Optional == "" && managed.Optional) {
			continue
		}
		if d.Scope != "" && d.Scope != "compile" && d.Scope != "runtime" {
			continue
		}
		dep := dependency{
			Group: d.GroupID, Artifact: d.ArtifactID, Version: normalizeVersion(d.Version), Classifier: d.Classifier,
			Compile: d.Scope != "runtime", Runtime: true,
			NoJar:   d.Type == "pom",
			Exclude: append(d.exclusions(), managed.Exclude...),
		}
		if d.Type == "test-jar" && dep.Classifier == "" {
			dep.Classifier = "tests"
		}
		out.Deps = append(out.Deps, dep)
	}
	return out
}

func (d xmlDependency) key() string {
	return d.GroupID + ":" + d.ArtifactID + ":" + d.Type + ":" + d.Classifier
}

func (d xmlDependency) interpolate(props map[string]string) xmlDependency {
	for _, s := range []*string{&d.GroupID, &d.ArtifactID, &d.Version, &d.Scope, &d.Type, &d.Classifier, &d.Optional} {
		*s = strings.TrimSpace(interpolate(strings.TrimSpace(*s), props))
	}
	ex := make([]xmlExclusion, len(d.Exclusions))
	for i, e := range d.Exclusions {
		ex[i] = xmlExclusion{GroupID: interpolate(strings.TrimSpace(e.GroupID), props), ArtifactID: interpolate(strings.TrimSpace(e.ArtifactID), props)}
	}
	d.Exclusions = ex
	return d
}

func (d xmlDependency) exclusions() []string {
	var out []string
	for _, e := range d.Exclusions {
		out = append(out, exclusionRule(e.GroupID, e.ArtifactID))
	}
	return out
}

func exclusionRule(group, artifact string) string {
	if group == "" {
		group = "*"
	}
	if artifact == "" {
		artifact = "*"
	}
	return group + ":" + artifact
}

func interpolate(s string, props map[string]string) string {
	for range 16 {
		start := strings.Index(s, "${")
		if start < 0 {
			return s
		}
		end := strings.Index(s[start:], "}")
		if end < 0 {
			return s
		}
		val, ok := props[s[start+2:start+end]]
		if !ok {
			return s
		}
		s = s[:start] + val + s[start+end+1:]
	}
	return s
}

// ---------------------------------------------------------------------------------------------------------------
// Gradle module metadata. Libraries such as Jackson publish version alignment only here, not in the POM.

type gradleModule struct {
	Variants []gradleVariant `json:"variants"`
}

type gradleVariant struct {
	Name         string                     `json:"name"`
	Attributes   map[string]json.RawMessage `json:"attributes"`
	Dependencies []gradleDependency         `json:"dependencies"`
	Constraints  []gradleDependency         `json:"dependencyConstraints"`
	Files        []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"files"`
	Capabilities []struct {
		Group string `json:"group"`
		Name  string `json:"name"`
	} `json:"capabilities"`
	AvailableAt *struct {
		Group   string `json:"group"`
		Module  string `json:"module"`
		Version string `json:"version"`
	} `json:"available-at"`
}

type gradleDependency struct {
	Group   string `json:"group"`
	Module  string `json:"module"`
	Version struct {
		Requires string `json:"requires"`
		Strictly string `json:"strictly"`
		Prefers  string `json:"prefers"`
	} `json:"version"`
	Attributes map[string]json.RawMessage `json:"attributes"`
	Excludes   []struct {
		Group  string `json:"group"`
		Module string `json:"module"`
	} `json:"excludes"`
	ThirdParty *struct {
		ArtifactSelector *struct {
			Type       string `json:"type"`
			Classifier string `json:"classifier"`
		} `json:"artifactSelector"`
	} `json:"thirdPartyCompatibility"`
}

func (d gradleDependency) version() string {
	for _, v := range []string{d.Version.Strictly, d.Version.Requires, d.Version.Prefers} {
		if v != "" {
			return normalizeVersion(v)
		}
	}
	return ""
}

func attr(attrs map[string]json.RawMessage, name string) string {
	return strings.Trim(string(attrs[name]), `"`)
}

func isPlatform(category string) bool {
	return category == "platform" || category == "enforced-platform"
}

// variantScore rates how well a variant fits a JVM consumer of the given usage; negative means incompatible.
func variantScore(c Coord, v gradleVariant, usage string) int {
	if u := attr(v.Attributes, "org.gradle.usage"); u != usage && u != usage+"-jars" {
		return -1
	}
	score := 0
	switch cat := attr(v.Attributes, "org.gradle.category"); {
	case cat == "" || cat == "library" || isPlatform(cat):
	default:
		return -1
	}
	switch attr(v.Attributes, "org.gradle.libraryelements") {
	case "", "jar", "aar":
		score += 4
	default:
		return -1
	}
	switch attr(v.Attributes, "org.gradle.dependency.bundling") {
	case "", "external":
	default:
		return -1
	}
	switch attr(v.Attributes, "org.jetbrains.kotlin.platform.type") {
	case "", "jvm":
	default:
		return -1
	}
	switch attr(v.Attributes, "org.gradle.jvm.environment") {
	case "standard-jvm":
		score += 2
	case "":
		score++
	}
	if len(v.Capabilities) > 0 {
		own := false
		for _, cp := range v.Capabilities {
			own = own || (cp.Group == c.Group && cp.Name == c.Artifact)
		}
		if !own {
			return -1 // an optional feature or test fixtures
		}
	}
	jvm := 0
	if s := attr(v.Attributes, "org.gradle.jvm.version"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n > jvmTarget {
			return -1
		}
		jvm = n
	}
	return score*100 + jvm
}

const jvmTarget = 27

func parseGradleModule(c Coord, data []byte) (*moduleMeta, error) {
	var gm gradleModule
	if err := json.Unmarshal(data, &gm); err != nil {
		return nil, fmt.Errorf("parse Gradle metadata of %s: %w", c, err)
	}
	pick := func(usage string) *gradleVariant {
		best, bestScore := -1, -1
		for i, v := range gm.Variants {
			if s := variantScore(c, v, usage); s > bestScore {
				best, bestScore = i, s
			}
		}
		if best < 0 {
			return nil
		}
		return &gm.Variants[best]
	}
	api, runtime := pick("java-api"), pick("java-runtime")
	if runtime == nil {
		return nil, nil // not a JVM library in Gradle's terms; the POM decides
	}
	out := &moduleMeta{}
	index := map[string]int{}
	add := func(v *gradleVariant, compile bool) {
		if v == nil {
			return
		}
		if v.AvailableAt != nil {
			v.Dependencies = append(v.Dependencies, gradleDependency{Group: v.AvailableAt.Group, Module: v.AvailableAt.Module})
			v.Dependencies[len(v.Dependencies)-1].Version.Requires = v.AvailableAt.Version
		}
		for _, d := range v.Dependencies {
			if isPlatform(attr(d.Attributes, "org.gradle.category")) {
				if ver := d.version(); ver != "" {
					out.Platforms = appendCoord(out.Platforms, Coord{Group: d.Group, Artifact: d.Module, Version: ver})
				}
				continue
			}
			dep := dependency{Group: d.Group, Artifact: d.Module, Version: d.version()}
			for _, e := range d.Excludes {
				dep.Exclude = append(dep.Exclude, exclusionRule(e.Group, e.Module))
			}
			if d.ThirdParty != nil && d.ThirdParty.ArtifactSelector != nil {
				dep.Classifier = d.ThirdParty.ArtifactSelector.Classifier
				dep.NoJar = d.ThirdParty.ArtifactSelector.Type == "pom"
			}
			key := dep.GA() + "@" + dep.Classifier + "|" + strings.Join(dep.Exclude, ",")
			i, ok := index[key]
			if !ok {
				i = len(out.Deps)
				index[key] = i
				out.Deps = append(out.Deps, dep)
			}
			if out.Deps[i].Version == "" {
				out.Deps[i].Version = dep.Version
			}
			out.Deps[i].Compile = out.Deps[i].Compile || compile
			out.Deps[i].Runtime = out.Deps[i].Runtime || !compile
		}
		for _, d := range v.Constraints {
			if ver := d.version(); ver != "" {
				out.Constraints = appendCoord(out.Constraints, Coord{Group: d.Group, Artifact: d.Module, Version: ver})
			}
		}
	}
	add(api, true)
	add(runtime, false)
	for _, f := range runtime.Files {
		if strings.HasSuffix(f.Name, ".jar") || strings.HasSuffix(f.URL, ".jar") {
			out.HasJar = true
			if f.URL != c.fileName("", "jar") {
				out.JarFile = f.URL
			}
			break
		}
	}
	return out, nil
}

func appendCoord(list []Coord, c Coord) []Coord {
	for _, x := range list {
		if x == c {
			return list
		}
	}
	return append(list, c)
}
