package abi

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"sort"
	"strings"
)

// HashJarABI computes a deterministic SHA-256 hash of the public/internal JVM ABI
// of a JAR file, ignoring method bodies (Code attributes), line numbers, and
// private members so implementation-only edits do not invalidate downstream modules.
func HashJarABI(jarPath string) (string, error) {
	zr, err := zip.OpenReader(jarPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()

	files := make([]*zip.File, 0, len(zr.File))
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.HasSuffix(f.Name, ".class") || strings.HasSuffix(f.Name, ".kotlin_module") {
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].Name < files[j].Name
	})

	h := sha256.New()
	for _, f := range files {
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return "", err
		}
		h.Write([]byte(f.Name))
		h.Write([]byte{0})
		if strings.HasSuffix(f.Name, ".class") {
			if err := hashClassABI(h, data); err != nil {
				// Fallback to raw class bytes if unusual format
				h.Write(data)
			}
		} else {
			h.Write(data)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type cpEntry struct {
	tag  byte
	utf8 string
	u16a uint16
	u16b uint16
	raw  []byte
}

// hashClassABI parses a JVM .class file and writes its non-private structural ABI
// (resolving constant pool indices to their canonical values so CP renumbering
// doesn't cause false invalidations).
func hashClassABI(w io.Writer, data []byte) error {
	if len(data) < 10 || binary.BigEndian.Uint32(data[0:4]) != 0xCAFEBABE {
		return io.ErrUnexpectedEOF
	}
	pos := 8 // skip magic + minor/major version
	cpCount := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2

	cp := make([]cpEntry, cpCount)
	for i := 1; i < cpCount; i++ {
		if pos >= len(data) {
			return io.ErrUnexpectedEOF
		}
		tag := data[pos]
		pos++
		switch tag {
		case 1: // Utf8
			if pos+2 > len(data) {
				return io.ErrUnexpectedEOF
			}
			l := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			if pos+l > len(data) {
				return io.ErrUnexpectedEOF
			}
			cp[i] = cpEntry{tag: tag, utf8: string(data[pos : pos+l])}
			pos += l
		case 3, 4: // Integer, Float
			if pos+4 > len(data) {
				return io.ErrUnexpectedEOF
			}
			cp[i] = cpEntry{tag: tag, raw: data[pos : pos+4]}
			pos += 4
		case 5, 6: // Long, Double (takes 2 slots)
			if pos+8 > len(data) {
				return io.ErrUnexpectedEOF
			}
			cp[i] = cpEntry{tag: tag, raw: data[pos : pos+8]}
			pos += 8
			i++
		case 7, 8, 16, 19, 20: // Class, String, MethodType, Module, Package
			if pos+2 > len(data) {
				return io.ErrUnexpectedEOF
			}
			cp[i] = cpEntry{tag: tag, u16a: binary.BigEndian.Uint16(data[pos : pos+2])}
			pos += 2
		case 9, 10, 11, 12, 17, 18: // Fieldref, Methodref, InterfaceMethodref, NameAndType, Dynamic, InvokeDynamic
			if pos+4 > len(data) {
				return io.ErrUnexpectedEOF
			}
			cp[i] = cpEntry{
				tag:  tag,
				u16a: binary.BigEndian.Uint16(data[pos : pos+2]),
				u16b: binary.BigEndian.Uint16(data[pos+2 : pos+4]),
			}
			pos += 4
		case 15: // MethodHandle
			if pos+3 > len(data) {
				return io.ErrUnexpectedEOF
			}
			cp[i] = cpEntry{tag: tag, raw: data[pos : pos+3]}
			pos += 3
		default:
			return io.ErrUnexpectedEOF
		}
	}

	cpName := func(idx uint16) string {
		if int(idx) >= len(cp) || idx == 0 {
			return ""
		}
		e := cp[idx]
		if e.tag == 1 {
			return e.utf8
		}
		if e.tag == 7 && int(e.u16a) < len(cp) {
			return cp[e.u16a].utf8
		}
		return ""
	}

	if pos+6 > len(data) {
		return io.ErrUnexpectedEOF
	}
	accessFlags := binary.BigEndian.Uint16(data[pos : pos+2])
	thisClass := binary.BigEndian.Uint16(data[pos+2 : pos+4])
	superClass := binary.BigEndian.Uint16(data[pos+4 : pos+6])
	pos += 6

	writeU16(w, accessFlags)
	writeStr(w, cpName(thisClass))
	writeStr(w, cpName(superClass))

	// Interfaces
	if pos+2 > len(data) {
		return io.ErrUnexpectedEOF
	}
	ifaceCount := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	ifaces := make([]string, 0, ifaceCount)
	for i := 0; i < ifaceCount; i++ {
		if pos+2 > len(data) {
			return io.ErrUnexpectedEOF
		}
		ifaces = append(ifaces, cpName(binary.BigEndian.Uint16(data[pos:pos+2])))
		pos += 2
	}
	sort.Strings(ifaces)
	for _, ifc := range ifaces {
		writeStr(w, ifc)
	}

	const accPrivate = 0x0002

	// Fields
	if pos+2 > len(data) {
		return io.ErrUnexpectedEOF
	}
	fieldCount := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	var fields []string
	for i := 0; i < fieldCount; i++ {
		if pos+8 > len(data) {
			return io.ErrUnexpectedEOF
		}
		fAccess := binary.BigEndian.Uint16(data[pos : pos+2])
		fName := cpName(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		fDesc := cpName(binary.BigEndian.Uint16(data[pos+4 : pos+6]))
		attrCount := int(binary.BigEndian.Uint16(data[pos+6 : pos+8]))
		pos += 8

		var sig, constVal string
		for a := 0; a < attrCount; a++ {
			if pos+6 > len(data) {
				return io.ErrUnexpectedEOF
			}
			aName := cpName(binary.BigEndian.Uint16(data[pos : pos+2]))
			aLen := int(binary.BigEndian.Uint32(data[pos+2 : pos+6]))
			pos += 6
			if pos+aLen > len(data) {
				return io.ErrUnexpectedEOF
			}
			if aName == "Signature" && aLen == 2 {
				sig = cpName(binary.BigEndian.Uint16(data[pos : pos+2]))
			} else if aName == "ConstantValue" && aLen == 2 {
				idx := binary.BigEndian.Uint16(data[pos : pos+2])
				if int(idx) < len(cp) {
					constVal = cp[idx].utf8 + hex.EncodeToString(cp[idx].raw)
				}
			}
			pos += aLen
		}
		if fAccess&accPrivate == 0 {
			fields = append(fields, fName+":"+fDesc+":"+sig+":"+constVal)
		}
	}
	sort.Strings(fields)
	for _, f := range fields {
		writeStr(w, f)
	}

	// Methods
	if pos+2 > len(data) {
		return io.ErrUnexpectedEOF
	}
	methodCount := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	var methods []string
	for i := 0; i < methodCount; i++ {
		if pos+8 > len(data) {
			return io.ErrUnexpectedEOF
		}
		mAccess := binary.BigEndian.Uint16(data[pos : pos+2])
		mName := cpName(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		mDesc := cpName(binary.BigEndian.Uint16(data[pos+4 : pos+6]))
		attrCount := int(binary.BigEndian.Uint16(data[pos+6 : pos+8]))
		pos += 8

		var sig, inlineCodeHash string
		for a := 0; a < attrCount; a++ {
			if pos+6 > len(data) {
				return io.ErrUnexpectedEOF
			}
			aName := cpName(binary.BigEndian.Uint16(data[pos : pos+2]))
			aLen := int(binary.BigEndian.Uint32(data[pos+2 : pos+6]))
			pos += 6
			if pos+aLen > len(data) {
				return io.ErrUnexpectedEOF
			}
			if aName == "Signature" && aLen == 2 {
				sig = cpName(binary.BigEndian.Uint16(data[pos : pos+2]))
			} else if aName == "Code" && mAccess&accPrivate == 0 {
				if ih, isInline := hashIfKotlinInlineCode(data[pos:pos+aLen], cp); isInline {
					inlineCodeHash = ih
				}
			}
			pos += aLen
		}
		if mAccess&accPrivate == 0 {
			methods = append(methods, mName+":"+mDesc+":"+sig+":"+inlineCodeHash)
		}
	}
	sort.Strings(methods)
	for _, m := range methods {
		writeStr(w, m)
	}

	// Class attributes (include Signature and RuntimeVisibleAnnotations / kotlin.Metadata)
	if pos+2 > len(data) {
		return nil
	}
	classAttrCount := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	for a := 0; a < classAttrCount; a++ {
		if pos+6 > len(data) {
			return io.ErrUnexpectedEOF
		}
		aName := cpName(binary.BigEndian.Uint16(data[pos : pos+2]))
		aLen := int(binary.BigEndian.Uint32(data[pos+2 : pos+6]))
		pos += 6
		if pos+aLen > len(data) {
			return io.ErrUnexpectedEOF
		}
		if aName == "Signature" && aLen == 2 {
			writeStr(w, cpName(binary.BigEndian.Uint16(data[pos:pos+2])))
		} else if aName == "RuntimeVisibleAnnotations" {
			writeStr(w, aName)
			_ = hashAnnotations(w, data[pos:pos+aLen], cp)
		}
		pos += aLen
	}
	return nil
}

func hashAnnotations(w io.Writer, buf []byte, cp []cpEntry) error {
	if len(buf) < 2 {
		return io.ErrUnexpectedEOF
	}
	pos := 0
	count := int(binary.BigEndian.Uint16(buf[pos : pos+2]))
	pos += 2
	for i := 0; i < count; i++ {
		next, err := hashAnnotation(w, buf, pos, cp)
		if err != nil {
			return err
		}
		pos = next
	}
	return nil
}

func hashAnnotation(w io.Writer, buf []byte, pos int, cp []cpEntry) (int, error) {
	if pos+4 > len(buf) {
		return 0, io.ErrUnexpectedEOF
	}
	typeIdx := binary.BigEndian.Uint16(buf[pos : pos+2])
	numPairs := int(binary.BigEndian.Uint16(buf[pos+2 : pos+4]))
	pos += 4
	if int(typeIdx) < len(cp) {
		writeStr(w, cp[typeIdx].utf8)
	}
	for i := 0; i < numPairs; i++ {
		if pos+2 > len(buf) {
			return 0, io.ErrUnexpectedEOF
		}
		nameIdx := binary.BigEndian.Uint16(buf[pos : pos+2])
		pos += 2
		if int(nameIdx) < len(cp) {
			writeStr(w, cp[nameIdx].utf8)
		}
		next, err := hashElementValue(w, buf, pos, cp)
		if err != nil {
			return 0, err
		}
		pos = next
	}
	return pos, nil
}

func hashElementValue(w io.Writer, buf []byte, pos int, cp []cpEntry) (int, error) {
	if pos >= len(buf) {
		return 0, io.ErrUnexpectedEOF
	}
	tag := buf[pos]
	pos++
	w.Write([]byte{tag})
	switch tag {
	case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's':
		if pos+2 > len(buf) {
			return 0, io.ErrUnexpectedEOF
		}
		idx := binary.BigEndian.Uint16(buf[pos : pos+2])
		pos += 2
		if int(idx) < len(cp) {
			writeStr(w, cp[idx].utf8)
			w.Write(cp[idx].raw)
		}
	case 'e':
		if pos+4 > len(buf) {
			return 0, io.ErrUnexpectedEOF
		}
		tIdx := binary.BigEndian.Uint16(buf[pos : pos+2])
		cIdx := binary.BigEndian.Uint16(buf[pos+2 : pos+4])
		pos += 4
		if int(tIdx) < len(cp) {
			writeStr(w, cp[tIdx].utf8)
		}
		if int(cIdx) < len(cp) {
			writeStr(w, cp[cIdx].utf8)
		}
	case 'c':
		if pos+2 > len(buf) {
			return 0, io.ErrUnexpectedEOF
		}
		idx := binary.BigEndian.Uint16(buf[pos : pos+2])
		pos += 2
		if int(idx) < len(cp) {
			writeStr(w, cp[idx].utf8)
		}
	case '@':
		return hashAnnotation(w, buf, pos, cp)
	case '[':
		if pos+2 > len(buf) {
			return 0, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint16(buf[pos : pos+2]))
		pos += 2
		for i := 0; i < n; i++ {
			next, err := hashElementValue(w, buf, pos, cp)
			if err != nil {
				return 0, err
			}
			pos = next
		}
	default:
		return 0, io.ErrUnexpectedEOF
	}
	return pos, nil
}

func writeU16(w io.Writer, v uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	w.Write(b[:])
}

func writeStr(w io.Writer, s string) {
	w.Write([]byte(s))
	w.Write([]byte{0})
}

// hashIfKotlinInlineCode inspects a JVM Code attribute's LocalVariableTable for Kotlin's
// "$i$f$" inline-function marker. If present, it hashes the bytecode and resolved constant
// pool literals so any edit to an inline function body invalidates downstream callers.
func hashIfKotlinInlineCode(codeAttr []byte, cp []cpEntry) (string, bool) {
	if len(codeAttr) < 8 {
		return "", false
	}
	codeLen := int(binary.BigEndian.Uint32(codeAttr[4:8]))
	pos := 8 + codeLen
	if pos+2 > len(codeAttr) {
		return "", false
	}
	excCount := int(binary.BigEndian.Uint16(codeAttr[pos : pos+2]))
	pos += 2 + excCount*8
	if pos+2 > len(codeAttr) {
		return "", false
	}
	subAttrCount := int(binary.BigEndian.Uint16(codeAttr[pos : pos+2]))
	pos += 2

	isInline := false
	for i := 0; i < subAttrCount; i++ {
		if pos+6 > len(codeAttr) {
			break
		}
		nameIdx := binary.BigEndian.Uint16(codeAttr[pos : pos+2])
		aLen := int(binary.BigEndian.Uint32(codeAttr[pos+2 : pos+6]))
		pos += 6
		if pos+aLen > len(codeAttr) {
			break
		}
		if int(nameIdx) < len(cp) && cp[nameIdx].utf8 == "LocalVariableTable" && aLen >= 2 {
			lvt := codeAttr[pos : pos+aLen]
			n := int(binary.BigEndian.Uint16(lvt[0:2]))
			lp := 2
			for j := 0; j < n && lp+10 <= len(lvt); j++ {
				varNameIdx := binary.BigEndian.Uint16(lvt[lp+4 : lp+6])
				if int(varNameIdx) < len(cp) && strings.HasPrefix(cp[varNameIdx].utf8, "$i$f$") {
					isInline = true
					break
				}
				lp += 10
			}
		}
		pos += aLen
		if isInline {
			break
		}
	}
	if !isInline {
		return "", false
	}

	h := sha256.New()
	h.Write(codeAttr[8 : 8+codeLen])
	// Also hash constant pool literal entries so string/numeric literal edits inside inline bodies invalidate callers
	for _, e := range cp {
		switch e.tag {
		case 1:
			h.Write([]byte(e.utf8))
			h.Write([]byte{0})
		case 3, 4, 5, 6:
			h.Write(e.raw)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), true
}
