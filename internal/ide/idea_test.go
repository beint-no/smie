package ide

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/testkit"
)

func TestWriteIdea(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml":                         "[workspace]\nname = \"shop\"\nmodules = [\"core\", \"web\"]\n",
		"core/src/main/java/core/Core.java": "package core;\npublic class Core { }\n",
		"web/smie.toml":                     "deps = [\":core\"]\ntest_deps = [\"org.junit.jupiter:junit-jupiter:6.1.3\"]\n",
		"web/src/main/java/web/Web.java":    "package web;\nclass Web extends core.Core { }\n",
		".idea/misc.xml":                    header + "<project version=\"4\">\n  <component name=\"Mine\" keep=\"yes\" />\n  <component name=\"ProjectRootManager\" version=\"2\" project-jdk-name=\"my-jdk\" />\n</project>\n",
		".idea/libraries/Smie__old.xml":     "old",
		".idea/libraries/other.xml":         "other",
	})
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	build, err := graph.Build(proj, graph.BuildOptions{})
	if err != nil || !build.OK {
		t.Fatalf("build: %v %+v", err, build)
	}
	for range 2 { // the second run must not add anything
		if err := WriteIdea(proj, build); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(dir, ".idea", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	misc := read("misc.xml")
	if !strings.Contains(misc, `name="Mine" keep="yes"`) || !strings.Contains(misc, `project-jdk-name="my-jdk"`) || strings.Count(misc, "ProjectRootManager") != 1 {
		t.Errorf("misc.xml: %s", misc)
	}
	web := read("modules/smie/web.iml")
	for _, want := range []string{`<orderEntry type="module" module-name="core" />`, `junit-jupiter:6.1.3" level="project" scope="TEST"`, `web/src/main/java" isTestSource="false"`} {
		if !strings.Contains(web, want) {
			t.Errorf("web.iml misses %s:\n%s", want, web)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".idea/libraries/Smie__old.xml")); err == nil {
		t.Error("an old library was left behind")
	}
	if read("libraries/other.xml") != "other" {
		t.Error("another library was changed")
	}
}
