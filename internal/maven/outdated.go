package maven

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Update is a newer version of something the workspace names.
type Update struct {
	Module  string `json:"module"` // group:artifact
	Current string `json:"current"`
	Latest  string `json:"latest"`
}

var unstable = regexp.MustCompile(`(?i)(^|[^a-z])(alpha|beta|rc|cr|m|dev|snapshot|eap|preview|pre|ea|b)[.-]?\d*($|[.+-])`)

// Outdated asks the repositories for newer versions. A stable version is only compared with stable ones.
func (r *Resolver) Outdated(coords []Coord) ([]Update, error) {
	latest, errs := make([]string, len(coords)), make([]error, len(coords))
	var wg sync.WaitGroup
	for i, c := range coords {
		wg.Go(func() { latest[i], errs[i] = r.latest(c) })
	}
	wg.Wait()
	var out []Update
	for i, c := range coords {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if latest[i] != c.Version {
			out = append(out, Update{c.GA(), c.Version, latest[i]})
		}
	}
	return out, nil
}

func (r *Resolver) latest(c Coord) (string, error) {
	dir, err := os.MkdirTemp("", "smie-versions-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	r.sem <- struct{}{}
	defer func() { <-r.sem }()
	best, found := c.Version, false
	var lastErr error
	for _, repo := range r.Repos {
		file := filepath.Join(dir, "maven-metadata.xml")
		url := strings.TrimRight(repo, "/") + "/" + strings.ReplaceAll(c.Group, ".", "/") + "/" + c.Artifact + "/maven-metadata.xml"
		if _, err := r.fetchRetrying(url, file, 8); err != nil {
			lastErr = err
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		var meta struct {
			Versions []string `xml:"versioning>versions>version"`
		}
		if err := xml.Unmarshal(data, &meta); err != nil {
			return "", fmt.Errorf("%s: %w", url, err)
		}
		found = true
		for _, v := range meta.Versions {
			if (!unstable.MatchString(v) || unstable.MatchString(c.Version)) && CompareVersions(v, best) > 0 {
				best = v
			}
		}
	}
	if !found {
		return "", fmt.Errorf("%s: %w", c.GA(), lastErr)
	}
	return best, nil
}
