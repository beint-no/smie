package checks

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/runner"
	"github.com/beint-no/smie/internal/testkit"
)

// TestPgwayTools runs the JUnit tests of the schema linter and the compactor.
func TestPgwayTools(t *testing.T) {
	if _, _, err := pgcluster.FindPostgres19Bin(); err != nil {
		t.Skip(err)
	}
	testkit.Home(t)
	t.Cleanup(func() { _ = pgcluster.Stop() })
	info, err := pgcluster.EnsureRunning()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"smie.toml": `[workspace]
name = "pgway-tools"
group = "com.example"
version = "1"
modules = ["tools"]
`,
		"tools/smie.toml": `deps = ["no.beint.pgway:core:3.2.4", "org.postgresql:postgresql:42.7.15"]
test_deps = ["org.junit.jupiter:junit-jupiter:6.1.3"]
`,
		"tools/src/test/resources/server.properties": fmt.Sprintf("url=%s\nuser=%s\npassword=%s\n", info.DatabaseURL(""), info.User, info.Password),
	}
	for from, to := range map[string]string{"pgway": "tools/src/main/java/smie/pgway", "pgway/test": "tools/src/test/java/smie/pgway"} {
		sources, _ := filepath.Glob(filepath.Join(from, "*.java"))
		for _, source := range sources {
			content, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			files[filepath.Join(to, filepath.Base(source))] = string(content)
		}
	}
	testkit.Write(t, dir, files)
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := runner.RunTests(proj, runner.TestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Build != nil {
		t.Fatalf("the tests do not compile: %+v", res.Build)
	}
	for _, f := range res.Failures {
		t.Errorf("%+v", f)
	}
	if !res.OK || res.Passed < 17 || res.Skipped > 0 {
		t.Errorf("passed %d, failed %d, skipped %d", res.Passed, res.Failed, res.Skipped)
	}
}
