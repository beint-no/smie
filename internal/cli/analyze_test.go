package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/analyzer"
	"github.com/beint-no/smie/internal/cli"
	"github.com/beint-no/smie/internal/testkit"
)

func TestAnalyzeCLI_OutDiffRankAndFailOn(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml":       "[workspace]\nname = \"w\"\nmodules = [\"mod-a\", \"mod-b\"]\n",
		"mod-a/smie.toml": "",
		"mod-b/smie.toml": "",
		"mod-a/src/main/kotlin/a/A.kt": `package a
import java.util.Date
fun a(flag: Boolean) {
    if (flag == true) println("a")
}
`,
		"mod-b/src/main/kotlin/b/B.kt": `package b
import java.io.File
fun b() { println("b") }
`,
	})

	out1 := filepath.Join(t.TempDir(), "baseline.json")
	code := cli.Run([]string{"analyze", "--rank", "--out", out1, dir})
	if code != 0 {
		t.Fatalf("default audit mode (--fail-on none) must exit 0, got %d", code)
	}

	raw, err := os.ReadFile(out1)
	if err != nil {
		t.Fatalf("read baseline report: %v", err)
	}
	var rep analyzer.Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("unmarshal baseline report: %v", err)
	}
	if rep.Counts.Warning != 2 || rep.Counts.Info != 1 {
		t.Fatalf("expected 2 warnings + 1 info, got %+v", rep.Counts)
	}

	// --fail-on warning must exit 1
	if code := cli.Run([]string{"analyze", "--rank", "--fail-on", "warning", dir}); code != 1 {
		t.Fatalf("expected exit 1 with --fail-on warning, got %d", code)
	}

	// --module mod-a scopes to mod-a only
	outModA := filepath.Join(t.TempDir(), "moda.json")
	if code := cli.Run([]string{"analyze", "--module", "mod-a", "--out", outModA, dir}); code != 0 {
		t.Fatalf("module scoped analyze failed: %d", code)
	}
	rawA, _ := os.ReadFile(outModA)
	var repA analyzer.Report
	_ = json.Unmarshal(rawA, &repA)
	if repA.Counts.Warning != 1 || repA.Counts.Info != 1 {
		t.Fatalf("expected mod-a 1 warning + 1 info, got %+v", repA.Counts)
	}

	// Shift lines in A.kt and add a new unused import in B.kt, then run --diff
	testkit.Write(t, dir, map[string]string{
		"mod-a/src/main/kotlin/a/A.kt": `package a
// shifted line 1
// shifted line 2
import java.util.Date
fun a(flag: Boolean) {
    if (flag == true) println("a")
}
`,
		"mod-b/src/main/kotlin/b/B.kt": `package b
import java.io.File
import java.net.URI
fun b() { println("b") }
`,
	})
	// --diff with --fail-on warning should fail because URI is a NEW warning
	if code := cli.Run([]string{"analyze", "--diff", out1, "--fail-on", "warning", dir}); code != 1 {
		t.Fatalf("expected exit 1 on new warning in --diff, got %d", code)
	}
	// --diff with --fail-on error should exit 0 (new finding is warning, not error)
	if code := cli.Run([]string{"analyze", "--diff", out1, "--fail-on", "error", dir}); code != 0 {
		t.Fatalf("expected exit 0 on --diff --fail-on error, got %d", code)
	}
}
