package graph

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

func TestMultiModuleBuildAndABIAvoidance(t *testing.T) {
	tmp := t.TempDir()
	testkit.Home(t)

	// Create 3-module workspace: core <- service <- app
	writeFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "test-ws"
kotlin = "2.5.20-Beta1"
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
	testkit.Home(t)

	writeFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "abi-soundness"
kotlin = "2.5.20-Beta1"
modules = ["lib", "caller"]
`)
	writeFile(t, filepath.Join(tmp, "lib", "src", "main", "kotlin", "Lib.kt"), `package abi
object Lib {
    const val MAGIC: Int = 10
    inline fun tag(x: String): String = "v1:$x"
}
object Plain {
    fun normal(x: Int): Int = x + 1
}
`)
	writeFile(t, filepath.Join(tmp, "caller", "smie.toml"), `deps = [":lib"]
`)
	writeFile(t, filepath.Join(tmp, "caller", "src", "main", "kotlin", "Caller.kt"), `package caller
import abi.Lib
import abi.Plain
fun run(): String = "${Lib.MAGIC}-${Lib.tag("ok")}-${Plain.normal(1)}"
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
}
object Plain {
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
}
object Plain {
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
}
object Plain {
    fun normal(x: Int): Int = x + 999
}
`)
	res, err = Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK || res.Built != 2 {
		t.Fatalf("inline fun body edit MUST invalidate caller: built=%d cached=%d", res.Built, res.Cached)
	}
}

func TestPortableLockfileAndStrictConfig(t *testing.T) {
	tmp := t.TempDir()
	testkit.Home(t)

	// 1. Strict config rejects typos/unknown keys immediately
	writeFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "strict-ws"
kotlin = "2.5.20-Beta1"
unknown_typo_key = "oops"
`)
	if _, err := config.Load(tmp); err == nil || !strings.Contains(err.Error(), "unknown_typo_key") {
		t.Fatalf("expected unknown_typo_key error, got: %v", err)
	}

	// 2. Valid workspace produces portable smie.lock with NO absolute machine paths
	writeFile(t, filepath.Join(tmp, "smie.toml"), `[workspace]
name = "lock-ws"
kotlin = "2.5.20-Beta1"
modules = ["a", "b"]
`)
	writeFile(t, filepath.Join(tmp, "a", "src", "main", "kotlin", "A.kt"), "package a\nfun a() = 1\n")
	writeFile(t, filepath.Join(tmp, "b", "smie.toml"), "deps = [\":a\"]\n")
	writeFile(t, filepath.Join(tmp, "b", "src", "main", "kotlin", "B.kt"), "package b\nfun b() = a.a() + 1\n")

	proj, err := config.Load(tmp)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK {
		t.Fatalf("Build failed: %+v err=%v", res, err)
	}

	lockBytes, err := os.ReadFile(filepath.Join(tmp, "smie.lock"))
	if err != nil {
		t.Fatalf("missing smie.lock: %v", err)
	}
	lockText := string(lockBytes)
	if !strings.Contains(lockText, "format_version = 3") {
		t.Fatalf("expected format_version = 3 in smie.lock:\n%s", lockText)
	}
	if strings.Contains(lockText, "path = ") || strings.Contains(lockText, tmp) {
		t.Fatalf("smie.lock must NOT contain machine-local absolute paths:\n%s", lockText)
	}

	// 3. Building a single target subset MUST keep smie.lock byte-identical (no lockfile churn!)
	resSub, err := Build(proj, BuildOptions{Targets: []string{"a"}, Jobs: 2})
	if err != nil || !resSub.OK || resSub.Cached != 1 {
		t.Fatalf("Subset build failed: %+v err=%v", resSub, err)
	}
	lockBytes2, _ := os.ReadFile(filepath.Join(tmp, "smie.lock"))
	if string(lockBytes2) != lockText {
		t.Fatalf("subset build modified smie.lock!")
	}
}

func TestLocalOverrideSubstitution(t *testing.T) {
	tmp := t.TempDir()
	testkit.Home(t)

	// External library checkout: extlib (publishes module "util" under group "no.test.ext")
	extDir := filepath.Join(tmp, "extlib")
	writeFile(t, filepath.Join(extDir, "smie.toml"), `[workspace]
name = "extlib"
group = "no.test.ext"
version = "1.0.0"
kotlin = "2.5.20-Beta1"
modules = ["util"]
`)
	writeFile(t, filepath.Join(extDir, "util", "src", "main", "kotlin", "ExtUtil.kt"), `package ext
object ExtUtil {
    fun localOnlyHelper(): String = "from-local-override"
}
`)

	// Consumer depends on a real Maven artifact (e.g. slf4j-api) AND overrides it via smie.local.toml
	consDir := filepath.Join(tmp, "consumer")
	writeFile(t, filepath.Join(consDir, "smie.toml"), `[workspace]
name = "consumer"
kotlin = "2.5.20-Beta1"
modules = ["app"]
`)
	// Override org.slf4j:slf4j-api -> extlib's "util" module? Match by artifact name: let's name extlib module "slf4j-api"!
	writeFile(t, filepath.Join(extDir, "smie.toml"), `[workspace]
name = "extlib"
group = "org.slf4j"
version = "2.0.17"
kotlin = "2.5.20-Beta1"
modules = ["slf4j-api"]
`)
	writeFile(t, filepath.Join(extDir, "slf4j-api", "src", "main", "kotlin", "ExtUtil.kt"), `package ext
object ExtUtil {
    fun localOnlyHelper(): String = "from-local-override"
}
`)
	writeFile(t, filepath.Join(consDir, "smie.local.toml"), `[overrides]
"org.slf4j:slf4j-api" = "../extlib"
`)
	writeFile(t, filepath.Join(consDir, "app", "smie.toml"), `deps = ["org.slf4j:slf4j-api:2.0.17"]
`)
	writeFile(t, filepath.Join(consDir, "app", "src", "main", "kotlin", "UseExt.kt"), `package app
import ext.ExtUtil
fun greet(): String = ExtUtil.localOnlyHelper()
`)

	proj, err := config.Load(consDir)
	if err != nil {
		t.Fatalf("Load consumer: %v", err)
	}
	res, err := Build(proj, BuildOptions{Jobs: 2})
	if err != nil || !res.OK {
		t.Fatalf("Build with local override failed: %+v err=%v", res, err)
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

// Every output has to survive being rebuilt over a copy that came from the cache, and an edit that is undone has to
// bring the old output back.
func TestEditAndUndo(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	source := func(name string) map[string]string {
		return map[string]string{"app/src/main/kotlin/App.kt": "package app\n\nannotation class Marker\n\nclass " + name + "\n\nfun main() = println(\"" + name + "\")\n"}
	}
	testkit.Write(t, dir, map[string]string{
		"smie.toml":                            "[workspace]\nname = \"edit\"\nmodules = [\"app\"]\n",
		"app/smie.toml":                        "type = \"spring-boot\"\nmain = \"app.AppKt\"\n",
		"app/src/main/resources/data/one.json": "{}",
	})
	build := func() (index, app string) {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		res, err := Build(proj, BuildOptions{Jobs: 2, PackageDist: true, WriteDevLaunch: true})
		if err != nil || !res.OK {
			t.Fatalf("build failed: %v %+v", err, res)
		}
		read := func(name string) string {
			b, err := os.ReadFile(filepath.Join(dir, ".smie", name))
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		return read("spring-index/app/META-INF/spring.components"), read("dist/app/application/application.jar")
	}
	testkit.Write(t, dir, source("First"))
	index1, app1 := build()
	testkit.Write(t, dir, source("Second"))
	_, app2 := build()
	if app1 == app2 {
		t.Error("the distribution did not change with the source")
	}
	testkit.Write(t, dir, source("First"))
	index3, app3 := build()
	if index3 != index1 || app3 != app1 {
		t.Error("undoing the edit did not bring the first output back")
	}
}
