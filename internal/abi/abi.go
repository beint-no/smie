// Package abi fingerprints what a module exposes to the modules compiled against it.
package abi

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strings"
)

const (
	accPrivate   = 0x0002
	accSynthetic = 0x1000
	accEnum      = 0x4000
	accModule    = 0x8000
)

// HashJarABI returns a hash that changes whenever something a dependent module can see at compile time changes.
//
// Method bodies, debug information and private members are left out, with these exceptions:
//   - A class that declares inline functions counts in full, together with its nested classes. The compiler copies the
//     body, including lambdas compiled to private methods or separate classes, into callers.
//   - Enums count in full. Riss loads them while generating OpenAPI specs and reads their constructor arguments.
//   - META-INF/services counts, because it says which generated registries exist.
func HashJarABI(jarPath string) (string, error) {
	zr, err := zip.OpenReader(jarPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()

	type entry struct {
		name  string
		data  []byte
		class *classFile
	}
	var entries []entry
	inlineOwners := map[string]bool{}
	for _, f := range zr.File {
		isClass := strings.HasSuffix(f.Name, ".class")
		if !isClass && !strings.HasSuffix(f.Name, ".kotlin_module") && !strings.HasPrefix(f.Name, "META-INF/services/") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return "", err
		}
		e := entry{name: f.Name, data: data}
		if isClass {
			if e.class, err = parseClass(data); err != nil {
				return "", fmt.Errorf("%s in %s: %w", f.Name, jarPath, err)
			}
			if e.class.declaresInline {
				inlineOwners[outermost(f.Name)] = true
			}
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	h := sha256.New()
	for _, e := range entries {
		switch {
		case e.class == nil, inlineOwners[outermost(e.name)], e.class.access&(accEnum|accModule) != 0:
			writeStr(h, e.name)
			h.Write(e.data)
		case e.class.local:
			continue // anonymous and local classes cannot be named from another module
		default:
			writeStr(h, e.name)
			h.Write(e.class.abi)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func outermost(name string) string {
	name = strings.TrimSuffix(name, ".class")
	dir := strings.LastIndexByte(name, '/') + 1
	if i := strings.IndexByte(name[dir:], '$'); i > 0 {
		return name[:dir+i]
	}
	return name
}

type classFile struct {
	access         uint16
	local          bool // has an enclosing method: anonymous, local or lambda class
	declaresInline bool
	abi            []byte
}

type constant struct {
	tag  byte
	text string
	a, b uint16
	raw  []byte
}

var errFormat = errors.New("malformed class file")

type reader struct {
	data []byte
	pos  int
	cp   []constant

	owner string // the class being parsed
}

// The parser panics with errFormat on truncated input; parseClass turns that into an error.
func (r *reader) take(n int) []byte {
	if n < 0 || r.pos+n > len(r.data) {
		panic(errFormat)
	}
	b := r.data[r.pos : r.pos+n]
	r.pos += n
	return b
}

func (r *reader) u1() byte   { return r.take(1)[0] }
func (r *reader) u2() uint16 { return binary.BigEndian.Uint16(r.take(2)) }
func (r *reader) u4() uint32 { return binary.BigEndian.Uint32(r.take(4)) }
func (r *reader) sub() *reader {
	n := r.u4()
	return &reader{data: r.take(int(n)), cp: r.cp, owner: r.owner}
}

func (r *reader) constant(i uint16) constant {
	if int(i) >= len(r.cp) {
		panic(errFormat)
	}
	return r.cp[i]
}

// value renders a constant by content, so renumbering the constant pool does not matter.
func (r *reader) value(i uint16) string {
	if i == 0 {
		return ""
	}
	switch c := r.constant(i); c.tag {
	case 1:
		return c.text
	case 7, 8, 16, 19, 20:
		return r.constant(c.a).text
	default:
		return string(c.raw)
	}
}

func parseClass(data []byte) (c *classFile, err error) {
	defer func() {
		if p := recover(); p != nil {
			if p != errFormat {
				panic(p)
			}
			err = errFormat
		}
	}()
	r := &reader{data: data}
	if r.u4() != 0xCAFEBABE {
		return nil, errFormat
	}
	r.u4() // version: fixed by the build
	r.cp = make([]constant, r.u2())
	for i := 1; i < len(r.cp); i++ {
		k := constant{tag: r.u1()}
		switch k.tag {
		case 1:
			k.text = string(r.take(int(r.u2())))
		case 3, 4:
			k.raw = r.take(4)
		case 5, 6:
			k.raw = r.take(8)
		case 7, 8, 16, 19, 20:
			k.a = r.u2()
		case 9, 10, 11, 12, 17, 18:
			k.a, k.b = r.u2(), r.u2()
		case 15:
			k.raw = r.take(3)
		default:
			return nil, errFormat
		}
		r.cp[i] = k
		if k.tag == 5 || k.tag == 6 {
			i++
		}
	}

	c = &classFile{access: r.u2()}
	h := sha256.New()
	writeU2(h, c.access)
	r.owner = r.value(r.u2())
	writeStr(h, r.owner)
	writeStr(h, r.value(r.u2()))
	n := r.u2()
	writeU2(h, n)
	for range n {
		writeStr(h, r.value(r.u2()))
	}
	for _, methods := range []bool{false, true} {
		for range r.u2() {
			access, name, desc := r.u2(), r.value(r.u2()), r.value(r.u2())
			m := sha256.New()
			for range r.u2() {
				attr, body := r.value(r.u2()), r.sub()
				if attr == "Code" {
					c.declaresInline = c.declaresInline || body.isInlineBody(name)
					continue
				}
				body.hashAttribute(m, attr)
			}
			if access&accPrivate != 0 {
				continue
			}
			// Order counts: annotation processors generate code in declaration order.
			fmt.Fprintf(h, "%v ", methods)
			writeU2(h, access)
			writeStr(h, name)
			writeStr(h, desc)
			h.Write(m.Sum(nil))
		}
	}
	for range r.u2() {
		attr, body := r.value(r.u2()), r.sub()
		if attr == "EnclosingMethod" {
			c.local = true
		}
		body.hashAttribute(h, attr)
	}
	c.abi = h.Sum(nil)
	return c, nil
}

// hashAttribute hashes the attributes that matter to a compiler or annotation processor. An attribute it does not
// know is hashed by its raw bytes: that can rebuild too much, never too little.
func (r *reader) hashAttribute(h hash.Hash, name string) {
	switch name {
	case "SourceFile", "SourceDebugExtension", "LineNumberTable", "LocalVariableTable", "LocalVariableTypeTable",
		"BootstrapMethods", "NestHost", "NestMembers", "EnclosingMethod", "Synthetic":
		return
	}
	if name != "InnerClasses" { // present as soon as a method body uses any nested class
		writeStr(h, name)
	}
	switch name {
	case "Signature", "ConstantValue":
		i := r.u2()
		h.Write([]byte{r.constant(i).tag})
		writeStr(h, r.value(i))
	case "Exceptions", "PermittedSubclasses":
		for range r.u2() {
			writeStr(h, r.value(r.u2()))
		}
	case "InnerClasses":
		for range r.u2() {
			inner, outer, simple, access := r.value(r.u2()), r.value(r.u2()), r.value(r.u2()), r.u2()
			// Entries for local classes, and for classes merely mentioned in a method body, say nothing about this class.
			if outer != "" && simple != "" && access&(accPrivate|accSynthetic) == 0 && outer == r.owner {
				writeStr(h, inner)
				writeU2(h, access)
			}
		}
	case "MethodParameters":
		for range r.u1() {
			writeStr(h, r.value(r.u2()))
			writeU2(h, r.u2())
		}
	case "AnnotationDefault":
		r.hashElement(h)
	case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
		r.hashAnnotations(h)
	case "RuntimeVisibleParameterAnnotations", "RuntimeInvisibleParameterAnnotations":
		for range r.u1() {
			r.hashAnnotations(h)
			writeStr(h, "|")
		}
	case "RuntimeVisibleTypeAnnotations", "RuntimeInvisibleTypeAnnotations":
		for range r.u2() {
			r.hashTypeAnnotation(h)
		}
	case "Record":
		for range r.u2() {
			writeStr(h, r.value(r.u2()))
			writeStr(h, r.value(r.u2()))
			for range r.u2() {
				attr := r.value(r.u2())
				r.sub().hashAttribute(h, attr)
			}
		}
	case "Deprecated":
	default:
		h.Write(r.data)
	}
}

func (r *reader) hashAnnotations(h hash.Hash) {
	for range r.u2() {
		r.hashAnnotation(h)
	}
}

func (r *reader) hashAnnotation(h hash.Hash) {
	name := r.value(r.u2())
	out := h
	if name == "Lkotlin/jvm/internal/SourceDebugExtension;" {
		out = sha256.New() // line numbers only
	}
	writeStr(out, name)
	for range r.u2() {
		writeStr(out, r.value(r.u2()))
		r.hashElement(out)
	}
}

func (r *reader) hashElement(h hash.Hash) {
	tag := r.u1()
	h.Write([]byte{tag})
	switch tag {
	case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's', 'c':
		writeStr(h, r.value(r.u2()))
	case 'e':
		writeStr(h, r.value(r.u2()))
		writeStr(h, r.value(r.u2()))
	case '@':
		r.hashAnnotation(h)
	case '[':
		n := r.u2()
		writeU2(h, n)
		for range n {
			r.hashElement(h)
		}
	default:
		panic(errFormat)
	}
}

func (r *reader) hashTypeAnnotation(h hash.Hash) {
	target := r.u1()
	h.Write([]byte{target})
	size := 0
	switch target {
	case 0x00, 0x01, 0x16:
		size = 1
	case 0x10, 0x11, 0x12, 0x17:
		size = 2
	case 0x13, 0x14, 0x15:
	default:
		panic(errFormat) // the other targets only occur inside Code
	}
	h.Write(r.take(size))
	path := r.u1()
	h.Write([]byte{path})
	h.Write(r.take(int(path) * 2))
	r.hashAnnotation(h)
}

// isInlineBody reports whether a method is itself a Kotlin inline function. The compiler marks inlined code with a
// "$i$f$name" local variable. Callers of inline functions carry the marker of the function they call, so the name has
// to match this method ("name", "name$default", "name-hash", ...).
func (r *reader) isInlineBody(method string) bool {
	r.take(4)
	r.take(int(r.u4()))
	r.take(int(r.u2()) * 8)
	for range r.u2() {
		attr, body := r.value(r.u2()), r.sub()
		if attr != "LocalVariableTable" {
			continue
		}
		for range body.u2() {
			body.take(4)
			variable := body.value(body.u2())
			body.take(4)
			if fn, ok := strings.CutPrefix(variable, "$i$f$"); ok && strings.HasPrefix(method, fn) {
				return true
			}
		}
	}
	return false
}

func writeU2(w io.Writer, v uint16) { _, _ = w.Write([]byte{byte(v >> 8), byte(v)}) }

func writeStr(w io.Writer, s string) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(s)))
	_, _ = w.Write(n[:])
	_, _ = io.WriteString(w, s)
}
