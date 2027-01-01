package checks

import (
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/testkit"
)

func TestModuleDependencies(t *testing.T) {
	testkit.Home(t)
	for _, c := range []struct{ name, app, want string }{
		{"an application needs a job only when it runs", "deps = [\":core\"]\nruntime_only = [\":job\"]\n", ""},
		{"a job in deps recompiles the application", "deps = [\":core\", \":job\"]\n", "app/smie.toml declares unused dependency :job. Move it to runtime_only"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.Write(t, dir, map[string]string{
				"smie.toml":                    "[workspace]\nname = \"shop\"\nmodules = [\"core\", \"job\", \"app\"]\n\n[[checks]]\nname = \"module-dependencies\"\nkind = \"module-deps\"\n",
				"core/smie.toml":               "",
				"core/src/main/kotlin/Core.kt": "package core\n\nclass Price(val amount: Int)\n",
				"job/smie.toml":                "deps = [\":core\"]\n",
				"job/src/main/kotlin/Job.kt":   "package job\n\nclass Job(val price: core.Price)\n",
				"app/smie.toml":                "type = \"spring-boot\"\nmain = \"app.AppKt\"\n" + c.app,
				"app/src/main/kotlin/App.kt":   "package app\n\nfun main() = println(core.Price(1).amount)\n",
			})
			proj, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			built, err := graph.Build(proj, graph.BuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !built.OK {
				t.Fatalf("%+v", built.Modules)
			}
			res, err := RunAll(proj, built, 2, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Results) != 1 || res.OK != (c.want == "") || !strings.Contains(res.Results[0].Error, c.want) {
				t.Errorf("want %q: %+v", c.want, res.Results)
			}
		})
	}
}
