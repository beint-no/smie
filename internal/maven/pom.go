package maven

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Coord represents a Maven GAV coordinate.
type Coord struct {
	Group    string
	Artifact string
	Version  string
}

func (c Coord) GA() string {
	return c.Group + ":" + c.Artifact
}

func (c Coord) String() string {
	if c.Version == "" {
		return c.GA()
	}
	return c.Group + ":" + c.Artifact + ":" + c.Version
}

// ParseCoord parses "group:artifact" or "group:artifact:version". Classifiers are not accepted: nothing we depend
// on needs one directly, and silently dropping it would put the wrong JAR on the classpath.
func ParseCoord(s string) (Coord, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, "/\\ @") {
			return Coord{}, fmt.Errorf("invalid Maven coordinate %q", s)
		}
	}
	switch len(parts) {
	case 2:
		return Coord{Group: parts[0], Artifact: parts[1]}, nil
	case 3:
		return Coord{Group: parts[0], Artifact: parts[1], Version: parts[2]}, nil
	}
	return Coord{}, fmt.Errorf("invalid Maven coordinate %q (want group:artifact or group:artifact:version)", s)
}

func (c Coord) fileName(classifier, ext string) string {
	if classifier != "" {
		classifier = "-" + classifier
	}
	return c.Artifact + "-" + c.Version + classifier + "." + ext
}

func (c Coord) dirPath() string {
	return strings.ReplaceAll(c.Group, ".", "/") + "/" + c.Artifact + "/" + c.Version
}

type xmlPOM struct {
	XMLName              xml.Name        `xml:"project"`
	GroupID              string          `xml:"groupId"`
	ArtifactID           string          `xml:"artifactId"`
	Version              string          `xml:"version"`
	Packaging            string          `xml:"packaging"`
	Parent               *xmlParent      `xml:"parent"`
	Properties           xmlProperties   `xml:"properties"`
	DependencyManagement []xmlDependency `xml:"dependencyManagement>dependencies>dependency"`
	Dependencies         []xmlDependency `xml:"dependencies>dependency"`
	Relocation           *xmlRelocation  `xml:"distributionManagement>relocation"`
}

type xmlRelocation struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
}

type xmlParent struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
}

type xmlDependency struct {
	GroupID    string         `xml:"groupId"`
	ArtifactID string         `xml:"artifactId"`
	Version    string         `xml:"version"`
	Scope      string         `xml:"scope"`
	Type       string         `xml:"type"`
	Classifier string         `xml:"classifier"`
	Optional   string         `xml:"optional"`
	Exclusions []xmlExclusion `xml:"exclusions>exclusion"`
}

type xmlExclusion struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
}

type xmlProperties struct {
	Entries map[string]string
}

func (p *xmlProperties) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	p.Entries = make(map[string]string)
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var val string
			if err := d.DecodeElement(&val, &t); err != nil {
				return err
			}
			p.Entries[t.Name.Local] = strings.TrimSpace(val)
		case xml.EndElement:
			if t.Name == start.Name {
				return nil
			}
		}
	}
}

// SmieHome returns the base directory for smie caches and tools.
func SmieHome() string {
	if v := os.Getenv("SMIE_HOME"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), ".smie")
	}
	return filepath.Join(home, ".smie")
}
