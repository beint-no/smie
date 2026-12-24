package checks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/testkit/library"
)

// An application uses the libraries it wants, and the others never get into its lock file.
func TestLibrariesWorkWithoutEachOther(t *testing.T) {
	if _, _, err := pgcluster.FindPostgres19Bin(); err != nil {
		t.Skip(err)
	}
	testkit.Home(t)
	t.Cleanup(func() { _ = pgcluster.Stop() })
	module := map[string]string{
		"vev":   "[vev]\nenabled = true\npackage = \"app.sql\"\nverify_table_usage = true\nverify_call_graph = true\n",
		"thim":  "[thim]\nenabled = true\nmodel_packages = [\"app\"]\ngenerated_package = \"app.generated\"\nvalidate_routes = false\n",
		"riss":  "[riss]\nenabled = true\nvalidation = true\ncatalog = false\n",
		"pgway": "[pgway]\nenabled = true\n",
	}
	for _, c := range []struct {
		name   string
		named  []string // in the workspace
		used   []string // by the module
		checks int
	}{
		{"none", nil, nil, 0},
		{"only Vev", []string{"vev"}, []string{"vev"}, 3},
		{"only Thim", []string{"thim"}, []string{"thim"}, 4},
		{"only Riss", []string{"riss"}, []string{"riss"}, 0},
		{"only Pgway", []string{"pgway"}, []string{"pgway"}, 1},
		{"Thim and Riss in one module", []string{"thim", "riss"}, []string{"thim", "riss"}, 4},
		{"named but not used", []string{"vev", "thim", "riss", "pgway"}, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			uses, toml := "", ""
			if len(c.named) > 0 {
				uses = library.Use(t, c.named...)
			}
			for _, name := range c.used {
				toml += module[name]
			}
			dir := t.TempDir()
			testkit.Write(t, dir, map[string]string{
				"smie.toml":                  workspace(uses, `["app"]`),
				"app/smie.toml":              toml,
				"app/src/main/kotlin/App.kt": "package app\n\ndata class HomePage(val title: String)\n",
				home:                         "<html><body><p th:text=\"${title}\"></p></body></html>\n",
				"app/src/main/resources/db/migration/V1__shop.sql": "CREATE TABLE product (id int PRIMARY KEY);\n",
			})
			if strings.Contains(toml, "[vev]") {
				testkit.Write(t, dir, map[string]string{
					"app/src/main/sql/count.sql":   "-- vev.name: count :one\n-- vev.scope: global\nSELECT count(*) AS total FROM product;\n",
					"app/src/main/kotlin/Count.kt": "package app\n\nfun count(tx: no.beint.vev.ReadScope): Long = app.sql.Queries.count(tx).total\n",
				})
			}
			proj, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			built, err := graph.Build(proj, graph.BuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !built.OK {
				t.Fatalf("%+v", built.Modules["app"])
			}
			res, err := RunAll(proj, built, 2, false)
			if err != nil {
				t.Fatal(err)
			}
			if !res.OK || res.Passed != c.checks {
				t.Errorf("want %d passed checks: %+v", c.checks, res.Results)
			}
			lock, err := os.ReadFile(filepath.Join(dir, "smie.lock"))
			if err != nil {
				t.Fatal(err)
			}
			for name := range module {
				if !strings.Contains(strings.Join(c.named, " "), name) && strings.Contains(string(lock), "no.beint."+name) {
					t.Errorf("smie.lock contains %s", name)
				}
			}
		})
	}
}
