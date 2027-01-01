package checks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/testkit/library"
)

func TestCompactMigrations(t *testing.T) {
	if _, _, err := pgcluster.FindPostgres19Bin(); err != nil {
		t.Skip(err)
	}
	testkit.Home(t)
	t.Cleanup(func() { _ = pgcluster.Stop() })

	pgway := library.Use(t, "pgway")
	compact := func(migrations map[string]string) (string, string, error) {
		dir := t.TempDir()
		testkit.Write(t, dir, map[string]string{
			"smie.toml": `[workspace]
name = "shop"
group = "com.example"
version = "1"
` + pgway + `modules = ["db"]
`,
			"db/smie.toml": "[pgway]\nenabled = true\n",
		})
		sql := filepath.Join(dir, "db/src/main/resources/db/migration")
		testkit.Write(t, sql, migrations)
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		deps, err := maven.ResolveWorkspace(dir, graph.WorkspaceRequest(proj), proj.Repositories, maven.UpdateLock)
		if err != nil {
			t.Fatal(err)
		}
		report, err := CompactMigrations(proj, proj.Modules["db"], deps)
		return sql, report, err
	}

	sql, report, err := compact(map[string]string{
		"V1__shop.sql":  "CREATE TABLE product (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL);\n",
		"V2__price.sql": "ALTER TABLE product ADD COLUMN price int NOT NULL CHECK (price >= 0);\nCREATE INDEX ON product (name);\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "Compacted V1..V2 into V1__shop.sql (1 tables, 1 indexes") {
		t.Errorf("report: %s", report)
	}
	v1, err := os.ReadFile(filepath.Join(sql, "V1__shop.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(v1), "-- pgway: replaces=V2:") || strings.Contains(string(v1), "ALTER TABLE") {
		t.Errorf("V1:\n%s", v1)
	}
	if _, err := os.Stat(filepath.Join(sql, "V2__price.sql")); !os.IsNotExist(err) {
		t.Errorf("V2 is still there: %v", err)
	}

	seeded := map[string]string{
		"V1__shop.sql": "CREATE TABLE product (id int PRIMARY KEY);\n",
		"V2__seed.sql": "INSERT INTO product VALUES (1);\n",
	}
	sql, _, err = compact(seeded)
	if err == nil || !strings.Contains(err.Error(), "insert rows") {
		t.Errorf("compacting migrations that insert rows: %v", err)
	}
	for name, content := range seeded {
		if got, _ := os.ReadFile(filepath.Join(sql, name)); string(got) != content {
			t.Errorf("%s was changed", name)
		}
	}
}
