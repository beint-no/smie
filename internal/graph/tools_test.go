package graph

import (
	"slices"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

// Generators and annotation processors can be modules of the same workspace.
func TestToolsFromTheWorkspace(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	generator := func(value string) string {
		return `package tool;
import java.nio.file.*;
public class Main {
    public static void main(String[] a) throws Exception {
        Path dir = Files.createDirectories(Path.of(a[0], "app"));
        Files.writeString(dir.resolve("Made.java"), "package app; public class Made { public static final String V = \"` + value + `\"; }");
    }
}
`
	}
	testkit.Write(t, dir, map[string]string{
		"smie.toml": "[workspace]\nname = \"tools\"\nmodules = [\"app\", \"processor\", \"tool\"]\n",
		"app/smie.toml": `annotation_processors = [":processor"]

[[generators]]
name = "made"
kind = "java-exec"
classpath_deps = [":tool"]
main_class = "tool.Main"
args = ["$OUT"]
output_kind = "java"
`,
		"app/src/main/java/app/App.java":    "package app;\n@Deprecated\npublic class App { String v = Made.V + app.Processed.class; }\n",
		"tool/src/main/java/tool/Main.java": generator("one"),
		"processor/src/main/resources/META-INF/services/javax.annotation.processing.Processor": "processor.P\n",
		"processor/src/main/java/processor/P.java": `package processor;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.TypeElement;
@SupportedAnnotationTypes("*")
public class P extends AbstractProcessor {
    private boolean done;
    @Override public SourceVersion getSupportedSourceVersion() { return SourceVersion.latest(); }
    @Override public boolean process(Set<? extends TypeElement> a, RoundEnvironment r) {
        if (done) return false;
        done = true;
        try (var w = processingEnv.getFiler().createSourceFile("app.Processed").openWriter()) {
            w.write("package app; public class Processed { }");
        } catch (java.io.IOException e) { throw new RuntimeException(e); }
        return false;
    }
}
`,
	})
	build := func() *BuildResult {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		res, err := Build(proj, BuildOptions{})
		if err != nil || !res.OK {
			t.Fatalf("build: %v %+v", err, res)
		}
		return res
	}
	build()
	if s := build().Modules["app"].Status; s != "cached" {
		t.Errorf("nothing changed, but app was %s", s)
	}
	testkit.Write(t, dir, map[string]string{"tool/src/main/java/tool/Main.java": generator("two")})
	if s := build().Modules["app"].Status; s != "built" {
		t.Errorf("the generator changed, but app was %s", s)
	}
}

func TestModuleReferencesAndKotlinVersion(t *testing.T) {
	load := func(module string) (*config.Project, error) {
		dir := t.TempDir()
		testkit.Write(t, dir, map[string]string{
			"smie.toml":     "[workspace]\nname = \"w\"\nkotlin = \"2.5.20\"\nmodules = [\"app\", \"lib\"]\n",
			"app/smie.toml": module,
			"lib/x":         "",
		})
		return config.Load(dir)
	}
	proj, err := load("deps = [\"org.jetbrains.kotlin:kotlin-reflect\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := proj.Modules["app"].MavenDeps; len(got) != 1 || got[0] != "org.jetbrains.kotlin:kotlin-reflect:2.5.20" {
		t.Errorf("Kotlin libraries follow the compiler, got %v", got)
	}
	for _, bad := range []string{"compile_only = [\":lib\"]\n", "annotation_processors = [\":nowhere\"]\n"} {
		if _, err := load(bad); err == nil || !strings.Contains(err.Error(), "app") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestBackendThreads(t *testing.T) {
	for _, c := range []struct {
		kotlin string
		args   []string
		want   []string
	}{
		{"2.5.20-Beta1", nil, []string{"-Xbackend-threads=0"}},
		{"2.5.20", []string{"-Wextra"}, []string{"-Wextra", "-Xbackend-threads=0"}},
		{"2.6.0", []string{"-Xbackend-threads=2"}, []string{"-Xbackend-threads=2"}},
	} {
		in, err := ModuleCompilerInputs(&config.Project{Kotlin: c.kotlin}, &config.Module{KotlinArgs: c.args}, nil, nil)
		if err != nil || !slices.Equal(in.KotlinArgs, c.want) {
			t.Errorf("Kotlin %s with %v: %v, %v", c.kotlin, c.args, in.KotlinArgs, err)
		}
	}
	_, err := ModuleCompilerInputs(&config.Project{Kotlin: "2.5.0"}, &config.Module{ID: "app"}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("Kotlin 2.5.0: %v", err)
	}
}
