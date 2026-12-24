package graph

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"

	"github.com/beint-no/smie/internal/cache"
)

// declarationsKey fingerprints Kotlin sources without the bodies of their functions. Symbol processors cannot see those,
// so sources with the same key generate the same code.
func declarationsKey(sc *cache.StatCache, components map[string]string, root string, files []string) (string, error) {
	parts := make([]string, 0, len(files))
	var other []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".kt") {
			other = append(other, f)
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256([]byte(declarations(string(src))))
		parts = append(parts, strings.TrimPrefix(f, root), hex.EncodeToString(sum[:]))
	}
	rest, err := sc.ComputeKeyFast(components, root, other)
	return cache.Key(append([]string{"declarations", rest}, parts...)...), err
}

// declarations returns Kotlin source without the contents of function bodies in braces. Their functions state a return
// type or return Unit, so a body never decides a signature. Expression bodies stay, because they can. So does anything
// the scanner is unsure about: source it cannot follow is returned whole.
func declarations(src string) string {
	var out strings.Builder
	kept := 0
	s := scanner{src: src}
	for s.pos < len(src) {
		start := s.pos
		if !s.next() {
			return src
		}
		if src[start:s.pos] != "fun" || (start > 0 && src[start-1] == '.') {
			continue
		}
		open, ok := s.bodyStart()
		if !ok {
			return src
		}
		if open < 0 {
			continue
		}
		s.pos = open + 1
		if !s.skipTo('}') {
			return src
		}
		out.WriteString(src[kept : open+1])
		kept = s.pos - 1
	}
	out.WriteString(src[kept:])
	return out.String()
}

// scanner steps over Kotlin tokens, so that brackets in comments, strings and quoted names do not count.
type scanner struct {
	src string
	pos int
}

// bodyStart finds the brace that opens the body of the function whose `fun` was just read. It has to be on the line
// where the signature ends. Otherwise the function counts as having no block body, and the position does not move.
func (s *scanner) bodyStart() (open int, ok bool) {
	from := s.pos
	defer func() { s.pos = from }()
	for s.pos < len(s.src) {
		switch s.src[s.pos] {
		case '{':
			if strings.HasPrefix(strings.TrimLeft(s.src[from:], " \t"), "interface") {
				return -1, true // fun interface
			}
			return s.pos, true
		case '\n', '=', ';', '}', ')', ']', ',':
			return -1, true
		case '(':
			s.pos++
			if !s.skipTo(')') {
				return -1, false
			}
		case '[':
			s.pos++
			if !s.skipTo(']') {
				return -1, false
			}
		default:
			if !s.next() {
				return -1, false
			}
		}
	}
	return -1, true
}

// skipTo moves past the bracket that closes the one before the current position.
func (s *scanner) skipTo(closing byte) bool {
	for s.pos < len(s.src) {
		c := s.src[s.pos]
		switch c {
		case closing:
			s.pos++
			return true
		case ')', ']', '}':
			return false
		}
		if !s.next() {
			return false
		}
		var inner byte
		switch c {
		case '(':
			inner = ')'
		case '[':
			inner = ']'
		case '{':
			inner = '}'
		default:
			continue
		}
		if !s.skipTo(inner) {
			return false
		}
	}
	return false
}

// next moves past one token: a word, a comment, a literal with everything in it, or a single character.
func (s *scanner) next() bool {
	rest := s.src[s.pos:]
	switch c := rest[0]; {
	case strings.HasPrefix(rest, "//"):
		if end := strings.IndexByte(rest, '\n'); end >= 0 {
			s.pos += end
		} else {
			s.pos = len(s.src)
		}
	case strings.HasPrefix(rest, "/*"):
		return s.comment()
	case c == '`':
		end := strings.IndexAny(rest[1:], "`\n")
		if end < 0 || rest[1+end] != '`' {
			return false
		}
		s.pos += end + 2
	case c == '\'':
		i := 1
		for i < len(rest) && rest[i] != '\'' && rest[i] != '\n' {
			if rest[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(rest) || rest[i] != '\'' {
			return false
		}
		s.pos += i + 1
	case c == '"' || c == '$':
		dollars := len(rest) - len(strings.TrimLeft(rest, "$"))
		s.pos += dollars
		if strings.HasPrefix(rest[dollars:], `"`) {
			return s.text(max(dollars, 1))
		}
	case wordChar(c):
		i := 1
		for i < len(rest) && wordChar(rest[i]) {
			i++
		}
		s.pos += i
	default:
		s.pos++
	}
	return true
}

func (s *scanner) comment() bool {
	depth := 0
	for s.pos < len(s.src) {
		switch rest := s.src[s.pos:]; {
		case strings.HasPrefix(rest, "/*"):
			depth++
			s.pos += 2
		case strings.HasPrefix(rest, "*/"):
			depth--
			s.pos += 2
			if depth == 0 {
				return true
			}
		default:
			s.pos++
		}
	}
	return false
}

// text moves past a string literal. Code in it starts with the given number of dollar signs and a brace.
func (s *scanner) text(dollars int) bool {
	raw := strings.HasPrefix(s.src[s.pos:], `"""`)
	if raw {
		s.pos += 3
	} else {
		s.pos++
	}
	seen := 0
	for s.pos < len(s.src) {
		c := s.src[s.pos]
		s.pos++
		switch {
		case c == '$':
			seen++
			continue
		case c == '{' && seen >= dollars:
			if !s.skipTo('}') {
				return false
			}
		case c == '\\' && !raw:
			s.pos++
		case c == '\n' && !raw:
			return false
		case c == '"' && !raw:
			return true
		case c == '"' && strings.HasPrefix(s.src[s.pos:], `""`):
			s.pos += 2
			for s.pos < len(s.src) && s.src[s.pos] == '"' {
				s.pos++ // quotes before the closing three belong to the text
			}
			return true
		}
		seen = 0
	}
	return false
}

func wordChar(c byte) bool {
	return c == '_' || c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
