package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

// A module's tests can need several JVMs with different settings, and files outside the module.
func TestRunsAndInputs(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml":        "[workspace]\nname = \"runs\"\nmodules = [\"core\"]\n",
		"fixtures/one.txt": "1",
		"core/smie.toml": `test_deps = ["org.junit.jupiter:junit-jupiter:6.1.3"]
test_inputs = ["../fixtures"]

[[test_runs]]
name = "without"
classes = ".*WithoutTest"
env = { LIBRARY = "missing" }

[[test_runs]]
name = "main"
main = "core.MainTest"
`,
		"core/src/test/resources/note.txt":  "original",
		"core/src/main/java/core/Core.java": "package core;\npublic class Core { }\n",
		"core/src/test/java/core/PlainTest.java": `package core;
import org.junit.jupiter.api.*;
class PlainTest {
    @Test void changesItsCopyOfAResource() throws Exception {
        java.nio.file.Files.writeString(java.nio.file.Path.of(getClass().getResource("/note.txt").toURI()), "changed");
    }
    @Test void plain() throws Exception {
        Assertions.assertNull(System.getenv("LIBRARY"));
        Assertions.assertEquals("1", java.nio.file.Files.readString(java.nio.file.Path.of("../fixtures/one.txt")));
    }
}
`,
		"core/src/test/java/core/WithoutTest.java": `package core;
import org.junit.jupiter.api.*;
class WithoutTest { @Test void without() { Assertions.assertEquals("missing", System.getenv("LIBRARY")); } }
`,
		"core/src/test/java/core/MainTest.java": `package core;
public class MainTest { public static void main(String[] a) { if (a.length > 0) System.exit(3); } }
`,
	})
	run := func(opts TestOptions) *TestSuiteResult {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		suite, err := RunTests(proj, opts)
		if err != nil {
			t.Fatal(err)
		}
		return suite
	}
	if s := run(TestOptions{}); !s.OK || s.Failed != 0 || s.Passed != 4 {
		t.Fatalf("first run: %+v", s)
	}
	if note, _ := os.ReadFile(filepath.Join(dir, "core/src/test/resources/note.txt")); string(note) != "original" {
		t.Errorf("a test changed the source of its resource to %q", note)
	}
	if s := run(TestOptions{}); !s.OK || s.Cached != 1 {
		t.Fatalf("second run: %+v", s)
	}
	testkit.Write(t, dir, map[string]string{"fixtures/one.txt": "2"})
	if s := run(TestOptions{}); s.OK || s.Failed != 1 {
		t.Fatalf("after changing a test input: %+v", s)
	}
	if s := run(TestOptions{Targets: []string{"core"}, Main: "core.MainTest"}); !s.OK {
		t.Errorf("main: %+v", s)
	}
	if s := run(TestOptions{Targets: []string{"core"}, Main: "core.MainTest", Args: []string{"fail"}}); s.OK {
		t.Error("a failing main class passed")
	}
}
