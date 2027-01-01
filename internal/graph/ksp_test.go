package graph_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/testkit/library"
)

// Packaging compiles with earlier generated code while the processors run. That must never decide what ships.
func TestPackagingWithEarlierGeneratedCode(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	source := "app/src/main/kotlin/app/Page.kt"
	page := func(price string) map[string]string {
		return map[string]string{source: "package app\n\ndata class PagePage(val title: String)\n\nfun price(): Int {\n    return " + price + "\n}\n"}
	}
	testkit.Write(t, dir, map[string]string{
		"smie.toml":     "[workspace]\nname = \"shop\"\ngroup = \"com.example\"\nversion = \"1\"\n" + library.Use(t, "thim") + "modules = [\"app\"]\n",
		"app/smie.toml": "[thim]\nenabled = true\nmodel_packages = [\"app\"]\ngenerated_package = \"app.generated\"\nvalidate_routes = false\n",
		"app/src/main/resources/templates/page.html": "<html><body><p th:text=\"${title}\"></p></body></html>\n",
	})
	jar := filepath.Join(dir, ".smie", "out", "app.jar")
	build := func(opts graph.BuildOptions) (*graph.BuildResult, []byte) {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		opts.PackageDist = true
		res, err := graph.Build(proj, opts)
		if res == nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(jar)
		return res, b
	}
	testkit.Write(t, dir, page("1"))
	if res, _ := build(graph.BuildOptions{}); !res.OK {
		t.Fatalf("first build: %+v", res.Modules["app"])
	}
	extra := filepath.Join(dir, ".smie", "ksp", "app", "kotlin", "Extra.kt")
	for _, c := range []struct{ name, price, extra string }{
		{"the earlier code is right", "2", ""},
		{"the earlier code is wrong", "3", "package app\n\nclass Extra\n"},
		{"the earlier code does not compile", "4", "package app\n\nclass Extra : Missing\n"},
	} {
		if c.extra != "" {
			if err := os.WriteFile(extra, []byte(c.extra), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		testkit.Write(t, dir, page(c.price))
		res, got := build(graph.BuildOptions{})
		if !res.OK {
			t.Fatalf("%s: %+v", c.name, res.Modules["app"])
		}
		if _, want := build(graph.BuildOptions{NoCache: true}); !bytes.Equal(got, want) {
			t.Errorf("%s: the JAR differs from one built without a cache", c.name)
		}
	}
	testkit.Write(t, dir, page("missing"))
	if res, _ := build(graph.BuildOptions{}); res.OK {
		t.Error("an error in the source was not reported")
	}
}
