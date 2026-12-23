package checks

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
)

var reAgentsAPILink = regexp.MustCompile(`\b(?:GET|POST|PUT|PATCH|DELETE) /(?:api|site)/[\w{}/.-]+`)

// runAgentsAPILinksCheck verifies explicit same-host HTTP references across all generated
// *.agents.json catalogs (100% parity with VerifyAgentsApiLinks.java, pure Go in < 2 ms).
func runAgentsAPILinksCheck(proj *config.Project, chk config.CheckConfig, store *cache.Store, sc *cache.StatCache, noCache bool) error {
	var specFiles []string
	var roots []string
	for _, id := range proj.ModuleOrder {
		if r := proj.Modules[id].Riss; r != nil && r.Enabled {
			roots = append(roots, filepath.Join(proj.RootDir, ".smie", "riss-spec", strings.ReplaceAll(id, ":", "__")))
		}
	}
	for _, in := range chk.Inputs {
		p := in
		if !filepath.IsAbs(p) {
			p = filepath.Join(proj.RootDir, p)
		}
		roots = append(roots, p)
	}
	seen := make(map[string]bool)
	for _, r := range roots {
		_ = filepath.WalkDir(r, func(p string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return nil
			}
			if strings.HasSuffix(de.Name(), ".agents.json") && !seen[p] {
				seen[p] = true
				specFiles = append(specFiles, p)
			}
			return nil
		})
	}
	sort.Strings(specFiles)
	if len(specFiles) == 0 {
		return fmt.Errorf("no *.agents.json catalogs found")
	}

	h := cache.NewKey()
	h.Write([]byte("agents-api-links:v1\n"))
	for _, f := range specFiles {
		fh, err := sc.HashFile(f)
		if err != nil {
			return err
		}
		h.Write([]byte(filepath.Base(f) + "=" + fh + "\n"))
	}
	cacheKey := hex.EncodeToString(h.Sum(nil))
	if !noCache && store.Passed(cacheKey) {
		return nil
	}

	routes := make(map[string]bool)
	var templates []*regexp.Regexp
	links := make(map[string]bool)

	for _, f := range specFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var catalog map[string]any
		if err := json.Unmarshal(raw, &catalog); err != nil {
			return fmt.Errorf("parse %s: %w", f, err)
		}
		if ops, ok := catalog["operations"].(map[string]any); ok {
			for _, v := range ops {
				if op, ok := v.(map[string]any); ok {
					method, _ := op["method"].(string)
					path, _ := op["path"].(string)
					if method == "" || path == "" {
						continue
					}
					route := method + " " + path
					routes[route] = true
					if strings.Contains(route, "{") {
						parts := strings.Split(route, "/")
						for i, part := range parts {
							if strings.HasPrefix(part, "{") {
								parts[i] = "[^/]+"
							} else {
								parts[i] = regexp.QuoteMeta(part)
							}
						}
						if rx, err := regexp.Compile("^" + strings.Join(parts, "/") + "$"); err == nil {
							templates = append(templates, rx)
						}
					}
				}
			}
		}
		collectAgentLinks(catalog, links)
	}

	if len(routes) == 0 {
		return fmt.Errorf("no AgentsAPI operations found")
	}

	var unknown []string
	for link := range links {
		if routes[link] {
			continue
		}
		matched := false
		for _, tpl := range templates {
			if tpl.MatchString(link) {
				matched = true
				break
			}
		}
		if !matched {
			unknown = append(unknown, link)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown AgentsAPI references: %v", unknown)
	}

	_ = store.PutPassed(cacheKey)
	return nil
}

func collectAgentLinks(v any, links map[string]bool) {
	switch val := v.(type) {
	case map[string]any:
		for _, item := range val {
			collectAgentLinks(item, links)
		}
	case []any:
		for _, item := range val {
			collectAgentLinks(item, links)
		}
	case string:
		for _, m := range reAgentsAPILink.FindAllString(val, -1) {
			m = strings.TrimSuffix(m, ".")
			links[m] = true
		}
	}
}
