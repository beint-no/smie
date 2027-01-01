package abi

import (
	"archive/zip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/worker"
)

func hashJava(t *testing.T, sources ...string) string {
	t.Helper()
	jdk, err := worker.FindJDK()
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	classes := filepath.Join(dir, "classes")
	args := []string{"-d", classes, "-g", "-parameters"}
	for i, src := range sources {
		sub := filepath.Join(dir, string(rune('a'+i)))
		name, _, _ := strings.Cut(src, ":")
		_, body, _ := strings.Cut(src, ":")
		path := filepath.Join(sub, name+".java")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	if out, err := exec.Command(jdk.Tool("javac"), args...).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	jar := filepath.Join(dir, "out.jar")
	f, err := os.Create(jar)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	if err := zw.AddFS(os.DirFS(classes)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	h, err := HashJarABI(jar)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHashSeesWhatDependentsSee(t *testing.T) {
	const ann = `Ann:import java.lang.annotation.*; @Retention(RetentionPolicy.RUNTIME) public @interface Ann { String value() default ""; int n() default %; }`
	cases := []struct {
		name          string
		before, after string
		same          bool
	}{
		{"method body", `A:public class A { public int f() { return 1; } }`, `A:public class A { public int f() { int x = 2; return x * 3; } }`, true},
		{"private member", `A:public class A { }`, `A:public class A { private int x; private void g() {} }`, true},
		{"anonymous class", `A:public class A { public Object f() { return null; } }`, `A:public class A { public Object f() { return new Object() { public int z; }; } }`, true},
		{"lambda", `A:public class A { public Runnable f() { return null; } }`, `A:public class A { public Runnable f() { return () -> {}; } }`, true},
		{"static nested class used in a body", `A:public class A { public int f() { return 1; } }`, `A:public class A { public int f() { return java.util.Map.Entry.class.hashCode(); } }`, true},
		{"new method", `A:public class A { }`, `A:public class A { public void g() {} }`, false},
		{"package-private member", `A:public class A { }`, `A:public class A { void g() {} }`, false},
		{"visibility", `A:public class A { public void g() {} }`, `A:public class A { protected void g() {} }`, false},
		{"static", `A:public class A { public void g() {} }`, `A:public class A { public static void g() {} }`, false},
		{"checked exception", `A:public class A { public void g() {} }`, `A:public class A { public void g() throws java.io.IOException {} }`, false},
		{"constant", `A:public class A { public static final int X = 1; }`, `A:public class A { public static final int X = 2; }`, false},
		{"parameter name", `A:public class A { public void g(int a) {} }`, `A:public class A { public void g(int b) {} }`, false},
		{"generic signature", `A:public class A { public java.util.List<String> g; }`, `A:public class A { public java.util.List<Integer> g; }`, false},
		{"class annotation", `A:public class A { }`, `A:@Deprecated public class A { }`, false},
		{"parameter annotation", `A:public class A { public void g(int a) {} }`, `A:public class A { public void g(@Ann int a) {} }`, false},
		{"annotation value", `A:public class A { @Ann("x") public int f; }`, `A:public class A { @Ann("y") public int f; }`, false},
		{"record component", `A:public record A(int a) {}`, `A:public record A(@Ann int a) {}`, false},
		{"sealed permits", `A:public sealed interface A { final class B implements A {} }`, `A:public sealed interface A { final class B implements A {} final class C implements A {} }`, false},
		{"final class", `A:public class A { }`, `A:public final class A { }`, false},
		{"enum constructor argument", `A:public enum A { X(1); public final int n; A(int n) { this.n = n; } }`, `A:public enum A { X(2); public final int n; A(int n) { this.n = n; } }`, false},
		{"method order", `A:public class A { public void f() {} public void g() {} }`, `A:public class A { public void g() {} public void f() {} }`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			one := strings.Replace(ann, "%", "1", 1)
			if got := hashJava(t, one, c.before) == hashJava(t, one, c.after); got != c.same {
				t.Errorf("same hash = %v, want %v", got, c.same)
			}
		})
	}
	t.Run("annotation default", func(t *testing.T) {
		if hashJava(t, strings.Replace(ann, "%", "1", 1)) == hashJava(t, strings.Replace(ann, "%", "2", 1)) {
			t.Error("a changed default is not seen")
		}
	})
}
