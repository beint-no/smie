package graph

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

func TestAffectedModules(t *testing.T) {
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml":            "[workspace]\nname = \"x\"\nmodules = [\"core\", \"db\", \"app\", \"app:nested\", \"other\"]\nvev = \"7.0.0\"\n",
		"core/smie.toml":       "",
		"db/smie.toml":         "",
		"app/smie.toml":        "deps = [\":core\"]\n[vev]\nenabled = true\npackage = \"x.sql\"\nmigrations = \"$ROOT/db/src/main/resources/db/migration\"\n",
		"app/nested/smie.toml": "",
		"other/smie.toml":      "test_deps = [\":core\"]\n",
		"db/src/main/resources/db/migration/V1__a.sql": "",
	})
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for changed, want := range map[string]string{
		"core/src/main/kotlin/A.kt":                    "app core other", // other only through its tests
		"app/src/main/kotlin/A.kt":                     "app",
		"app/nested/src/main/kotlin/A.kt":              "app:nested",
		"db/src/main/resources/db/migration/V1__a.sql": "app db", // the queries are compiled against the migrations
		"README.md": "",
		"smie.lock": "app app:nested core db other",
	} {
		got := map[string]bool{}
		for _, id := range AffectedModules(proj, []string{filepath.Join(proj.RootDir, changed)}) {
			got[id] = true
		}
		if s := strings.Join(sortedKeys(got), " "); s != want {
			t.Errorf("%s affects %q, want %q", changed, s, want)
		}
	}
}
