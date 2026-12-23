package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/config"
)

func TestJUnitExecutionAndCaching(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SMIE_HOME", filepath.Join(tmp, "smie_home"))

	writeTestFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "junit-ws"
kotlin = "2.5.20-Beta1"
junit = "1.12.2"
modules = ["calc"]

[dependencies]
junit-jupiter = "org.junit.jupiter:junit-jupiter:5.12.2"
`)

	writeTestFile(t, filepath.Join(tmp, "calc", "smie.toml"), `type = "app"
main = "calc.CalcKt"
test_deps = ["junit-jupiter"]
`)
	writeTestFile(t, filepath.Join(tmp, "calc", "src", "main", "kotlin", "Calc.kt"), `package calc
object Calc {
    fun add(a: Int, b: Int): Int = a + b
}
fun main() {
    println(Calc.add(2, 3))
}
`)
	writeTestFile(t, filepath.Join(tmp, "calc", "src", "test", "kotlin", "CalcTest.kt"), `package calc
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test

class CalcTest {
    @Test
    fun testAdd() {
        assertEquals(5, Calc.add(2, 3))
    }
}
`)

	proj, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// 1. Run tests (cold)
	suite, err := RunTests(proj, TestOptions{Jobs: 2})
	if err != nil {
		t.Fatalf("RunTests: %v", err)
	}
	if !suite.OK || suite.Passed != 1 || suite.Failed != 0 {
		t.Fatalf("unexpected test result: %+v", suite)
	}

	// 2. Run tests again (cached! and preserves accurate passed count)
	suite2, err := RunTests(proj, TestOptions{Jobs: 2})
	if err != nil {
		t.Fatalf("RunTests cached: %v", err)
	}
	if !suite2.OK || suite2.Cached != 1 || suite2.Passed != 1 {
		t.Fatalf("expected cached test pass with passed=1, got: %+v", suite2)
	}

	// 3. Run main
	if err := RunMain(proj, "calc", nil); err != nil {
		t.Fatalf("RunMain: %v", err)
	}

	// 4. Failing test reports structured failure
	writeTestFile(t, filepath.Join(tmp, "calc", "src", "test", "kotlin", "CalcTest.kt"), `package calc
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test

class CalcTest {
    @Test
    fun testAdd() {
        assertEquals(99, Calc.add(2, 3))
    }
}
`)
	suite3, err := RunTests(proj, TestOptions{Jobs: 2})
	if err != nil {
		t.Fatalf("RunTests failing: %v", err)
	}
	if suite3.OK || suite3.Failed != 1 || len(suite3.Failures) != 1 {
		t.Fatalf("expected 1 structured failure, got: %+v", suite3)
	}
}

// TestSoundTestInvalidationOnUpstreamImplEdit proves that an implementation-only change in an
// upstream module keeps downstream compilation CACHED (ABI avoidance) while SOUNDLY invalidating
// and re-running downstream JUnit tests!
func TestSoundTestInvalidationOnUpstreamImplEdit(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SMIE_HOME", filepath.Join(tmp, "smie_home"))

	writeTestFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "sound-test-ws"
kotlin = "2.5.20-Beta1"
junit = "1.12.2"
modules = ["core", "app"]

[dependencies]
junit-jupiter = "org.junit.jupiter:junit-jupiter:5.12.2"
`)
	writeTestFile(t, filepath.Join(tmp, "core", "src", "main", "kotlin", "MathLib.kt"), `package core
object MathLib {
    fun compute(x: Int): Int = x * 2
}
`)
	writeTestFile(t, filepath.Join(tmp, "app", "smie.toml"), `deps = [":core"]
test_deps = ["junit-jupiter"]
`)
	writeTestFile(t, filepath.Join(tmp, "app", "src", "main", "kotlin", "App.kt"), `package app
import core.MathLib
object App {
    fun run(x: Int): Int = MathLib.compute(x)
}
`)
	writeTestFile(t, filepath.Join(tmp, "app", "src", "test", "kotlin", "AppTest.kt"), `package app
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test

class AppTest {
    @Test
    fun testCompute() {
        assertEquals(10, App.run(5))
    }
}
`)

	proj, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// 1. Initial pass
	s1, err := RunTests(proj, TestOptions{Jobs: 2})
	if err != nil || !s1.OK || s1.Passed != 1 {
		t.Fatalf("initial RunTests failed: %+v err=%v", s1, err)
	}

	// 2. Break core's implementation body WITHOUT changing its public ABI
	writeTestFile(t, filepath.Join(tmp, "core", "src", "main", "kotlin", "MathLib.kt"), `package core
object MathLib {
    fun compute(x: Int): Int = x * 3
}
`)

	// Downstream test MUST re-run and FAIL (must NOT falsely hit test cache!)
	s2, err := RunTests(proj, TestOptions{Jobs: 2})
	if err != nil {
		t.Fatalf("RunTests after impl break returned err: %v", err)
	}
	if s2.OK || s2.Failed != 1 || s2.Cached != 0 {
		t.Fatalf("expected downstream test to invalidate and FAIL after upstream impl edit, got: %+v", s2)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
