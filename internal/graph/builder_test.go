package graph

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/config"
)

func TestMultiModuleBuildAndABIAvoidance(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SMIE_HOME", filepath.Join(tmp, "smie_home"))

	// Create 3-module workspace: core <- service <- app
	writeFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "test-ws"
kotlin = "2.5.20-Beta1"
jvm = "25"
modules = ["core", "service", "app"]
`)

	writeFile(t, filepath.Join(tmp, "core", "src", "main", "kotlin", "Core.kt"), `package example.core
class Greeter {
    fun greet(name: String): String {
        val prefix = "Hello"
        return "$prefix, $name!"
    }
}
`)
	writeFile(t, filepath.Join(tmp, "core", "src", "main", "java", "example", "core", "JavaUtil.java"), `package example.core;
public class JavaUtil {
    public static String upper(String s) {
        return s.toUpperCase();
    }
}
`)

	writeFile(t, filepath.Join(tmp, "service", "smie.toml"), `deps = [":core"]
`)
	writeFile(t, filepath.Join(tmp, "service", "src", "main", "kotlin", "Service.kt"), `package example.service
import example.core.Greeter
import example.core.JavaUtil

class WelcomeService {
    fun welcome(name: String): String = JavaUtil.upper(Greeter().greet(name))
}
`)

	writeFile(t, filepath.Join(tmp, "app", "smie.toml"), `type = "app"
main = "example.app.MainKt"
deps = [":service"]
`)
	writeFile(t, filepath.Join(tmp, "app", "src", "main", "kotlin", "Main.kt"), `package example.app
import example.service.WelcomeService

fun main() {
    println(WelcomeService().welcome("Smie"))
}
`)

	proj, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// 1. Cold build
	res, err := Build(proj, BuildOptions{Jobs: 4})
	if err != nil {
		t.Fatalf("Cold Build: %v", err)
	}
	if !res.OK {
		for id, mr := range res.Modules {
			t.Logf("module %s: status=%s err=%s diags=%+v", id, mr.Status, mr.Error, mr.Diagnostics)
		}
		t.Fatalf("Cold Build failed")
	}
	if res.Built != 3 || res.Cached != 0 {
		t.Fatalf("Cold Build counts = built:%d cached:%d, want 3/0", res.Built, res.Cached)
	}

	// 2. No-op repeat build (100% cached)
	res2, err := Build(proj, BuildOptions{Jobs: 4})
	if err != nil {
		t.Fatalf("No-op Build: %v", err)
	}
	if !res2.OK || res2.Built != 0 || res2.Cached != 3 {
		t.Fatalf("No-op Build = ok:%v built:%d cached:%d, want true/0/3", res2.OK, res2.Built, res2.Cached)
	}

	// 3. Implementation-only edit in core (should NOT rebuild service or app!)
	writeFile(t, filepath.Join(tmp, "core", "src", "main", "kotlin", "Core.kt"), `package example.core
class Greeter {
    fun greet(name: String): String {
        val prefix = "Hi there"
        return "$prefix, $name!"
    }
}
`)
	res3, err := Build(proj, BuildOptions{Jobs: 4})
	if err != nil {
		t.Fatalf("Impl-only Build: %v", err)
	}
	if !res3.OK || res3.Built != 1 || res3.Cached != 2 {
		t.Fatalf("Impl-only Build = ok:%v built:%d cached:%d, want true/1/2 (ABI avoidance!)", res3.OK, res3.Built, res3.Cached)
	}

	// 4. Compilation error produces structured diagnostic
	writeFile(t, filepath.Join(tmp, "service", "src", "main", "kotlin", "Service.kt"), `package example.service
class WelcomeService {
    fun welcome(name: String): Int = "not an int"
}
`)
	res4, err := Build(proj, BuildOptions{Jobs: 4})
	if err != nil {
		t.Fatalf("Error Build: %v", err)
	}
	if res4.OK {
		t.Fatalf("Expected compilation error")
	}
	svcRes := res4.Modules["service"]
	if svcRes == nil || svcRes.Status != "failed" || len(svcRes.Diagnostics) == 0 {
		t.Fatalf("Expected structured diagnostics on service, got: %+v", svcRes)
	}
}

func TestABISoundnessConstValAndInlineFun(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SMIE_HOME", filepath.Join(tmp, "smie_home"))

	writeFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "abi-soundness"
kotlin = "2.5.20-Beta1"
modules = ["lib", "caller"]
`)
	writeFile(t, filepath.Join(tmp, "lib", "src", "main", "kotlin", "Lib.kt"), `package abi
object Lib {
    const val MAGIC: Int = 10
    inline fun tag(x: String): String = "v1:$x"
    fun normal(x: Int): Int = x + 1
}
`)
	writeFile(t, filepath.Join(tmp, "caller", "smie.toml"), `deps = [":lib"]
`)
	writeFile(t, filepath.Join(tmp, "caller", "src", "main", "kotlin", "Caller.kt"), `package caller
import abi.Lib
fun run(): String = "${Lib.MAGIC}-${Lib.tag("ok")}-${Lib.normal(1)}"
`)

	proj, err := config.Load(tmp)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK || res.Built != 2 {
		t.Fatalf("Initial build failed: %+v err=%v", res, err)
	}

	// 1. Normal function body edit -> caller MUST be cached!
	writeFile(t, filepath.Join(tmp, "lib", "src", "main", "kotlin", "Lib.kt"), `package abi
object Lib {
    const val MAGIC: Int = 10
    inline fun tag(x: String): String = "v1:$x"
    fun normal(x: Int): Int = x + 999
}
`)
	res, err = Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK || res.Built != 1 || res.Cached != 1 {
		t.Fatalf("Normal impl edit should cache caller: built=%d cached=%d", res.Built, res.Cached)
	}

	// 2. const val edit -> caller MUST rebuild!
	writeFile(t, filepath.Join(tmp, "lib", "src", "main", "kotlin", "Lib.kt"), `package abi
object Lib {
    const val MAGIC: Int = 42
    inline fun tag(x: String): String = "v1:$x"
    fun normal(x: Int): Int = x + 999
}
`)
	res, err = Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK || res.Built != 2 {
		t.Fatalf("const val edit MUST invalidate caller: built=%d cached=%d", res.Built, res.Cached)
	}

	// 3. inline fun body edit -> caller MUST rebuild!
	writeFile(t, filepath.Join(tmp, "lib", "src", "main", "kotlin", "Lib.kt"), `package abi
object Lib {
    const val MAGIC: Int = 42
    inline fun tag(x: String): String = "v2:$x"
    fun normal(x: Int): Int = x + 999
}
`)
	res, err = Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK || res.Built != 2 {
		t.Fatalf("inline fun body edit MUST invalidate caller: built=%d cached=%d", res.Built, res.Cached)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
