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
jvm = "25"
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

	// 2. Run tests again (cached!)
	suite2, err := RunTests(proj, TestOptions{Jobs: 2})
	if err != nil {
		t.Fatalf("RunTests cached: %v", err)
	}
	if !suite2.OK || suite2.Cached != 1 {
		t.Fatalf("expected cached test pass, got: %+v", suite2)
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

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
