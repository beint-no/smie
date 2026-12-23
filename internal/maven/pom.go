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

func ParseCoord(s string) (Coord, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	switch len(parts) {
	case 2:
		return Coord{Group: parts[0], Artifact: parts[1]}, nil
	case 3:
		return Coord{Group: parts[0], Artifact: parts[1], Version: parts[2]}, nil
	default:
		// Handle group:artifact:version@ext or group:artifact:classifier:version
		if len(parts) >= 3 {
			return Coord{Group: parts[0], Artifact: parts[1], Version: parts[2]}, nil
		}
		return Coord{}, fmt.Errorf("invalid Maven coordinate %q", s)
	}
}

func (c Coord) RepoPath(ext string) string {
	groupPath := strings.ReplaceAll(c.Group, ".", "/")
	return fmt.Sprintf("%s/%s/%s/%s-%s.%s", groupPath, c.Artifact, c.Version, c.Artifact, c.Version, ext)
}

type xmlPOM struct {
	XMLName              xml.Name          `xml:"project"`
	GroupID              string            `xml:"groupId"`
	ArtifactID           string            `xml:"artifactId"`
	Version              string            `xml:"version"`
	Packaging            string            `xml:"packaging"`
	Parent               *xmlParent        `xml:"parent"`
	Properties           xmlProperties     `xml:"properties"`
	DependencyManagement []xmlDependency   `xml:"dependencyManagement>dependencies>dependency"`
	Dependencies         []xmlDependency   `xml:"dependencies>dependency"`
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
