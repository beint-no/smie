package graph

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

// Whatever is edited, an incremental build must give the JAR a build from scratch gives, or fail like it does.
func TestIncrementalEqualsClean(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	files := map[string]string{
		"smie.toml":                    "[workspace]\nname = \"inc\"\nmodules = [\"lib\", \"app\"]\n",
		"lib/smie.toml":                "",
		"lib/src/main/kotlin/Lib.kt":   "package lib\n\nconst val LIB = 1\n\ninline fun lib(f: () -> Int) = f() + 1\n",
		"app/smie.toml":                "deps = [\":lib\"]\n",
		"app/src/main/java/app/J.java": "package app;\n\npublic class J { public static final int J = 1; public int j() { return A.LIMIT; } public String p() { return A.pick(\"x\") + A.gone(); } }\n",
		"app/src/main/kotlin/A.kt":     "@file:JvmName(\"A\")\npackage app\n\nconst val LIMIT = 1\n\nfun pick(v: Any) = \"any $v\"\n\nfun price(n: Int) = n\n\nfun gone() = 1\n\nenum class S { ON }\n",
		"app/src/main/kotlin/B.kt": "package app\n\nfun use() = \"${LIMIT + J.J + lib.LIB + lib.lib { 2 }} ${pick(\"x\")} ${price(1)}\"\n\n" +
			"fun state(s: S): Int = when (s) {\n    S.ON -> 1\n}\n",
	}
	for i := range incrementalMinFiles {
		files[fmt.Sprintf("app/src/main/kotlin/F%d.kt", i)] = fmt.Sprintf("package app\n\nclass F%d\n", i)
	}
	testkit.Write(t, dir, files)
	jar := filepath.Join(dir, ".smie", "out", "app.jar")
	build := func(opts BuildOptions) (bool, []byte) {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		opts.Jobs = 2
		res, err := Build(proj, opts)
		if res == nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(jar)
		return res.OK, b
	}
	if ok, _ := build(BuildOptions{}); !ok {
		t.Fatal("first build failed")
	}
	state := filepath.Join(dir, ".smie", "incremental", "app.key")
	javaKey := filepath.Join(dir, ".smie", "incremental", "app", "java.key")
	for _, edit := range []struct{ name, file, from, to string }{
		{"first incremental build", "app/src/main/kotlin/B.kt", "price(1)", "price(3)"},
		{"body", "app/src/main/kotlin/B.kt", "price(3)", "price(2)"},
		{"constant", "app/src/main/kotlin/A.kt", "LIMIT = 1", "LIMIT = 2"},
		{"default argument", "app/src/main/kotlin/A.kt", "price(n: Int) = n", "price(n: Int, m: Int = 3) = n * m"},
		{"overload", "app/src/main/kotlin/A.kt", "enum class", "fun pick(v: String) = \"string $v\"\n\nenum class"},
		{"function Java calls removed", "app/src/main/kotlin/A.kt", "fun gone() = 1", ""},
		{"function Java calls back", "app/src/main/kotlin/A.kt", "enum class", "fun gone() = \"back\"\n\nenum class"},
		{"annotation", "app/src/main/kotlin/A.kt", "fun gone()", "@Deprecated(\"use pick\") fun gone()"},
		{"Java constant", "app/src/main/java/app/J.java", "J = 1", "J = 2"},
		{"constant in another module", "lib/src/main/kotlin/Lib.kt", "LIB = 1", "LIB = 2"},
		{"inline function in another module", "lib/src/main/kotlin/Lib.kt", "f() + 1", "f() + 2"},
		{"missing enum branch", "app/src/main/kotlin/A.kt", "{ ON }", "{ ON, OFF }"},
		{"added enum branch", "app/src/main/kotlin/B.kt", "S.ON -> 1", "S.ON -> 1\n    S.OFF -> 0"},
		{"removed class", "app/src/main/kotlin/F1.kt", "class F1", "class G1"},
	} {
		path := filepath.Join(dir, edit.file)
		was, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		now := bytes.Replace(was, []byte(edit.from), []byte(edit.to), 1)
		if bytes.Equal(was, now) {
			t.Fatalf("%s: nothing to edit", edit.name)
		}
		testkit.Write(t, dir, map[string]string{edit.file: string(now)})
		before, _ := os.Stat(javaKey)
		ok, incremental := build(BuildOptions{})
		if after, err := os.Stat(javaKey); edit.name == "body" && (err != nil || !after.ModTime().Equal(before.ModTime())) {
			t.Errorf("Java was compiled again after an edit it cannot see")
		}
		if _, err := os.Stat(state); err != nil {
			t.Errorf("%s: not compiled incrementally", edit.name)
		}
		cleanOK, clean := build(BuildOptions{PackageDist: true})
		if ok != cleanOK {
			t.Errorf("%s: incremental build passed=%v, from scratch passed=%v", edit.name, ok, cleanOK)
		}
		if ok && !bytes.Equal(incremental, clean) {
			t.Errorf("%s: the incremental JAR differs from one built from scratch", edit.name)
		}
	}
}
