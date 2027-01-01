package graph

import "testing"

func TestDeclarations(t *testing.T) {
	for name, c := range map[string]struct{ src, want string }{
		"block body":           {"fun a(): Int {\n    return 1\n}\nval x = 1", "fun a(): Int {}\nval x = 1"},
		"expression body":      {"fun a() = listOf(1).map { it }", "fun a() = listOf(1).map { it }"},
		"default argument":     {"fun a(f: () -> Int = { 1 }) { f() }", "fun a(f: () -> Int = { 1 }) {}"},
		"no body":              {"interface A {\n    fun a(): Int\n    class B { val c = 1 }\n}", "interface A {\n    fun a(): Int\n    class B { val c = 1 }\n}"},
		"no body on one line":  {"interface A { fun a() }\nclass B { val c = 1 }", "interface A { fun a() }\nclass B { val c = 1 }"},
		"fun, tab, interface":  {"fun\tinterface A { fun a(): Int }", "fun\tinterface A { fun a(): Int }"},
		"fun interface":        {"fun interface A { fun a(): Int }", "fun interface A { fun a(): Int }"},
		"receiver, generics":   {"fun <T : Any> (T.() -> Unit).a(): List<T> where T : B { x() }", "fun <T : Any> (T.() -> Unit).a(): List<T> where T : B {}"},
		"strings":              {"fun a() { b(\"}\\\"\", '}', '\\'', \"${c(\"}\")}\", \"\"\"}\"${d}\"\"\"\") }\nval x = 1", "fun a() {}\nval x = 1"},
		"dollar strings":       {"fun a() { b($$\"\"\"{\"x\": ${ \"\"\") }\nval x = 1", "fun a() {}\nval x = 1"},
		"comments":             {"fun a() { /* } /* } */ } */ b() // }\n}\nval x = 1", "fun a() {}\nval x = 1"},
		"quoted name":          {"fun `a { b`() { c() }\nval x = 1", "fun `a { b`() {}\nval x = 1"},
		"fun in a comment":     {"// fun a() {\nval x = 1 }", "// fun a() {\nval x = 1 }"},
		"fun in a string":      {"val s = \"fun a() { 1 }\"", "val s = \"fun a() { 1 }\""},
		"word with fun":        {"val funny = run { 1 }", "val funny = run { 1 }"},
		"getter":               {"val a: Int get() { return 1 }", "val a: Int get() { return 1 }"},
		"annotation":           {"@A(\"{\") fun a(@B(\"}\") b: Int) { c() }", "@A(\"{\") fun a(@B(\"}\") b: Int) {}"},
		"brace on next line":   {"fun a()\n{ b() }", "fun a()\n{ b() }"},
		"unbalanced is whole":  {"fun a() { b( }\nval x = 1", "fun a() { b( }\nval x = 1"},
		"unfinished is whole":  {"fun a() { \"abc", "fun a() { \"abc"},
		"nested and following": {"class A {\n  fun a() { fun b() { c() } }\n  fun d() { e() }\n}", "class A {\n  fun a() {}\n  fun d() {}\n}"},
	} {
		if got := declarations(c.src); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}
