package publish

import (
	"bytes"
	"cmp"
	"encoding/xml"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
)

type pomXML struct {
	XMLName      xml.Name        `xml:"project"`
	Namespace    string          `xml:"xmlns,attr"`
	Model        string          `xml:"modelVersion"`
	Group        string          `xml:"groupId"`
	Artifact     string          `xml:"artifactId"`
	Version      string          `xml:"version"`
	Name         string          `xml:"name"`
	Description  string          `xml:"description"`
	URL          string          `xml:"url"`
	Licenses     []pomLicense    `xml:"licenses>license"`
	Developers   []pomDeveloper  `xml:"developers>developer"`
	SCM          pomSCM          `xml:"scm"`
	Dependencies []pomDependency `xml:"dependencies>dependency,omitempty"`
}

type pomLicense struct {
	Name string `xml:"name"`
	URL  string `xml:"url"`
}

type pomDeveloper struct {
	ID   string `xml:"id"`
	Name string `xml:"name"`
	URL  string `xml:"url"`
}

type pomSCM struct {
	Connection string `xml:"connection"`
	Developer  string `xml:"developerConnection"`
	URL        string `xml:"url"`
}

type pomDependency struct {
	Group    string `xml:"groupId"`
	Artifact string `xml:"artifactId"`
	Version  string `xml:"version"`
	Scope    string `xml:"scope"`
}

func pom(proj *config.Project, m *config.Module, coord maven.Coord, deps *maven.Resolution, kotlin bool) ([]byte, error) {
	about := config.PublishConfig{}
	if proj.Publish != nil {
		about = *proj.Publish
	}
	if own := m.Publish; own != nil {
		about.Description = cmp.Or(own.Description, about.Description)
		if len(own.Licenses) > 0 {
			about.Licenses = own.Licenses
		}
	}
	if len(about.Licenses) == 0 {
		about.Licenses = map[string]string{"Apache-2.0": "https://www.apache.org/licenses/LICENSE-2.0.txt"}
	}
	var licenses []pomLicense
	for _, name := range slices.Sorted(maps.Keys(about.Licenses)) {
		licenses = append(licenses, pomLicense{name, about.Licenses[name]})
	}
	repo, err := url.Parse(about.URL)
	if err != nil {
		return nil, err
	}
	owner, _, found := strings.Cut(strings.Trim(repo.Path, "/"), "/")
	if repo.Scheme != "https" || !found {
		return nil, fmt.Errorf("[publish] url must be the repository, like https://github.com/owner/name, not %q", about.URL)
	}
	if about.Description == "" {
		return nil, fmt.Errorf("[publish] needs a description")
	}
	doc := pomXML{
		Namespace: "http://maven.apache.org/POM/4.0.0", Model: "4.0.0",
		Group: coord.Group, Artifact: coord.Artifact, Version: coord.Version,
		Name: proj.ArtifactTitle(m), Description: about.Description, URL: about.URL,
		Licenses:   licenses,
		Developers: []pomDeveloper{{owner, cmp.Or(about.Developer, owner), "https://" + repo.Host + "/" + owner}},
		SCM:        pomSCM{"scm:git:" + about.URL + ".git", "scm:git:ssh://git@" + repo.Host + repo.Path + ".git", about.URL},
	}

	// Dependencies a consumer compiles against have scope compile, the others are only needed at run time.
	add := func(c maven.Coord, scope string) {
		if !slices.ContainsFunc(doc.Dependencies, func(d pomDependency) bool { return d.Group == c.Group && d.Artifact == c.Artifact }) {
			doc.Dependencies = append(doc.Dependencies, pomDependency{c.Group, c.Artifact, c.Version, scope})
		}
	}
	if kotlin {
		add(maven.Coord{Group: "org.jetbrains.kotlin", Artifact: "kotlin-stdlib", Version: proj.Kotlin}, "compile")
	}
	for _, list := range []struct {
		modules, coords []string
		scope           string
	}{{m.ProjectAPIDeps, m.MavenAPIDeps, "compile"}, {m.ProjectDeps, m.MavenDeps, "runtime"}, {m.RuntimeProjectDeps, m.RuntimeOnlyMaven, "runtime"}} {
		for _, id := range list.modules {
			add(maven.Coord{Group: proj.Group, Artifact: proj.ArtifactID(proj.Modules[id]), Version: proj.Version}, list.scope)
		}
		for _, raw := range list.coords {
			c, err := maven.ParseCoord(raw)
			if err != nil {
				return nil, err
			}
			if c.Version == "" {
				c.Version = deps.Main[c.GA()]
			}
			if c.Version == "" {
				return nil, fmt.Errorf("no version for %s", raw)
			}
			add(c, list.scope)
		}
	}
	body, err := xml.MarshalIndent(doc, "", "  ")
	body = bytes.Replace(body, []byte("\n  <dependencies></dependencies>"), nil, 1)
	return append([]byte(xml.Header), append(body, '\n')...), err
}
