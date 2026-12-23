package analyzer

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"
)

// ===== Fast Kotlin Lexer =====

type ktTokKind uint8

const (
	ktIdent ktTokKind = iota
	ktNumber
	ktString
	ktChar
	ktOp
	ktComment
	ktKDoc
	ktNewline
)

type ktToken struct {
	kind       ktTokKind
	val        string
	line       int
	backticked bool
}

type ktLexResult struct {
	tokens         []ktToken
	templateIdents map[string]bool
	kdocIdents     map[string]bool
	suppressAll    map[string]bool // file-level @file:Suppress(...) keys
}

var (
	reKDocBracket = regexp.MustCompile(`\[([A-Za-z_][A-Za-z0-9_.]*)\]`)
	reKDocTagRef  = regexp.MustCompile(`@(?:see|throws|exception|sample)\s+([A-Za-z_][A-Za-z0-9_.]*)`)
)

// Operator / delegate / convention names that Kotlin invokes syntactically without naming them in source.
var implicitKotlinOperators = map[string]bool{
	"getValue": true, "setValue": true, "provideDelegate": true,
	"plus": true, "minus": true, "times": true, "div": true, "rem": true,
	"inc": true, "dec": true, "unaryPlus": true, "unaryMinus": true, "not": true,
	"rangeTo": true, "rangeUntil": true, "contains": true,
	"get": true, "set": true, "invoke": true, "compareTo": true,
	"iterator": true, "next": true, "hasNext": true,
	"plusAssign": true, "minusAssign": true, "timesAssign": true, "divAssign": true, "remAssign": true,
	"component1": true, "component2": true, "component3": true, "component4": true, "component5": true,
	"component6": true, "component7": true, "component8": true, "component9": true, "component10": true,
}

var guaranteedNonNullBoolMethods = map[string]bool{
	"isEmpty": true, "isNotEmpty": true, "isBlank": true, "isNotBlank": true,
	"isNullOrEmpty": true, "isNullOrBlank": true,
	"contains": true, "containsKey": true, "containsValue": true,
	"startsWith": true, "endsWith": true, "equals": true,
	"any": true, "all": true, "none": true, "matches": true,
	"exists": true, "isPresent": true,
}

func lexKotlin(src string) ktLexResult {
	res := ktLexResult{
		tokens:         make([]ktToken, 0, len(src)/8+16),
		templateIdents: make(map[string]bool),
		kdocIdents:     make(map[string]bool),
		suppressAll:    make(map[string]bool),
	}
	n := len(src)
	i := 0
	line := 1

	for i < n {
		c := src[i]
		if c == '\n' {
			res.tokens = append(res.tokens, ktToken{kind: ktNewline, val: "\n", line: line})
			line++
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}

		// Line comment //
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			res.tokens = append(res.tokens, ktToken{kind: ktComment, val: src[start:i], line: line})
			continue
		}

		// Block comment /* ... */ (supports Kotlin nested block comments!) or KDoc /** ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			startLine := line
			isKDoc := i+2 < n && src[i+2] == '*' && !(i+3 < n && src[i+3] == '/')
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if src[i] == '\n' {
					line++
					i++
				} else if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
				} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			body := src[start:i]
			if isKDoc {
				res.tokens = append(res.tokens, ktToken{kind: ktKDoc, val: body, line: startLine})
				extractKDocIdents(body, res.kdocIdents)
			} else {
				res.tokens = append(res.tokens, ktToken{kind: ktComment, val: body, line: startLine})
			}
			continue
		}

		// Raw triple-quoted string """ ... """
		if c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			startLine := line
			i += 3
			contentStart := i
			for i < n {
				if src[i] == '\n' {
					line++
					i++
					continue
				}
				if src[i] == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
					// Consume trailing quotes beyond 3 (Kotlin allows """foo"""" -> ending with ")
					for i+3 < n && src[i+3] == '"' {
						i++
					}
					contentEnd := i
					i += 3
					extractTemplateIdents(src[contentStart:contentEnd], true, res.templateIdents)
					res.tokens = append(res.tokens, ktToken{kind: ktString, val: `"""`, line: startLine})
					break
				}
				i++
			}
			continue
		}

		// Regular string "..."
		if c == '"' {
			startLine := line
			i++
			contentStart := i
			for i < n {
				ch := src[i]
				if ch == '\\' && i+1 < n {
					i += 2
					continue
				}
				if ch == '\n' {
					line++
				}
				if ch == '"' {
					contentEnd := i
					i++
					extractTemplateIdents(src[contentStart:contentEnd], false, res.templateIdents)
					res.tokens = append(res.tokens, ktToken{kind: ktString, val: src[contentStart:contentEnd], line: startLine})
					break
				}
				i++
			}
			continue
		}

		// Char literal '...'
		if c == '\'' {
			startLine := line
			i++
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '\'' {
					i++
					break
				}
				if src[i] == '\n' {
					line++
					break
				}
				i++
			}
			res.tokens = append(res.tokens, ktToken{kind: ktChar, val: "'", line: startLine})
			continue
		}

		// Backticked identifier `foo bar`
		if c == '`' {
			startLine := line
			i++
			start := i
			for i < n && src[i] != '`' && src[i] != '\n' {
				i++
			}
			name := src[start:i]
			if i < n && src[i] == '`' {
				i++
			}
			res.tokens = append(res.tokens, ktToken{kind: ktIdent, val: name, line: startLine, backticked: true})
			continue
		}

		// Identifier (ASCII fast path + Unicode letters)
		if isIdentStart(src, i) {
			start := i
			for i < n && isIdentPart(src, i) {
				i++
			}
			res.tokens = append(res.tokens, ktToken{kind: ktIdent, val: src[start:i], line: line})
			continue
		}

		// Number literal
		if c >= '0' && c <= '9' {
			start := i
			for i < n && (src[i] >= '0' && src[i] <= '9' || src[i] == '_' || src[i] == '.' ||
				src[i] == 'x' || src[i] == 'X' || src[i] == 'L' || src[i] == 'f' || src[i] == 'F' ||
				(src[i] >= 'a' && src[i] <= 'f') || (src[i] >= 'A' && src[i] <= 'F')) {
				if src[i] == '.' && i+1 < n && src[i+1] == '.' {
					break // range 0..10
				}
				i++
			}
			res.tokens = append(res.tokens, ktToken{kind: ktNumber, val: src[start:i], line: line})
			continue
		}

		// Multi-character operators
		if i+2 < n {
			tri := src[i : i+3]
			if tri == "===" || tri == "!==" {
				res.tokens = append(res.tokens, ktToken{kind: ktOp, val: tri, line: line})
				i += 3
				continue
			}
		}
		if i+1 < n {
			two := src[i : i+2]
			switch two {
			case "==", "!=", "<=", ">=", "&&", "||", "?.", "?:", "::", "->", "..", "+=", "-=", "*=", "/=", "%=", "++", "--", "!!":
				res.tokens = append(res.tokens, ktToken{kind: ktOp, val: two, line: line})
				i += 2
				continue
			}
		}

		res.tokens = append(res.tokens, ktToken{kind: ktOp, val: src[i : i+1], line: line})
		i++
	}

	return res
}

func isIdentStart(s string, i int) bool {
	c := s[i]
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
		return true
	}
	if c >= 0x80 {
		for _, r := range s[i:] {
			return unicode.IsLetter(r)
		}
	}
	return false
}

func isIdentPart(s string, i int) bool {
	c := s[i]
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
		return true
	}
	if c >= 0x80 {
		for _, r := range s[i:] {
			return unicode.IsLetter(r) || unicode.IsDigit(r)
		}
	}
	return false
}

func extractKDocIdents(body string, out map[string]bool) {
	for _, m := range reKDocBracket.FindAllStringSubmatch(body, -1) {
		for _, seg := range strings.Split(m[1], ".") {
			if seg != "" {
				out[seg] = true
			}
		}
	}
	for _, m := range reKDocTagRef.FindAllStringSubmatch(body, -1) {
		for _, seg := range strings.Split(m[1], ".") {
			if seg != "" {
				out[seg] = true
			}
		}
	}
}

func extractTemplateIdents(content string, raw bool, out map[string]bool) {
	n := len(content)
	for i := 0; i < n; i++ {
		if !raw && content[i] == '\\' && i+1 < n {
			i++
			continue
		}
		if content[i] != '$' {
			continue
		}
		if i+1 >= n {
			break
		}
		if content[i+1] == '{' {
			// Scan balanced ${ ... } and extract every identifier inside
			depth := 1
			j := i + 2
			exprStart := j
			inStr := false
			for j < n && depth > 0 {
				ch := content[j]
				if inStr {
					if ch == '\\' && j+1 < n {
						j += 2
						continue
					}
					if ch == '"' {
						inStr = false
					}
					j++
					continue
				}
				if ch == '"' {
					inStr = true
				} else if ch == '{' {
					depth++
				} else if ch == '}' {
					depth--
					if depth == 0 {
						break
					}
				}
				j++
			}
			expr := content[exprStart:j]
			extractIdentsFromExpr(expr, out)
			i = j
		} else if isIdentStart(content, i+1) {
			start := i + 1
			j := start
			for j < n && isIdentPart(content, j) {
				j++
			}
			out[content[start:j]] = true
			i = j - 1
		}
	}
}

func extractIdentsFromExpr(expr string, out map[string]bool) {
	n := len(expr)
	for i := 0; i < n; {
		if expr[i] == '"' {
			i++
			for i < n {
				if expr[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if expr[i] == '"' {
					i++
					break
				}
				i++
			}
			continue
		}
		if expr[i] == '`' {
			i++
			start := i
			for i < n && expr[i] != '`' {
				i++
			}
			if i > start {
				out[expr[start:i]] = true
			}
			if i < n {
				i++
			}
			continue
		}
		if isIdentStart(expr, i) {
			start := i
			for i < n && isIdentPart(expr, i) {
				i++
			}
			out[expr[start:i]] = true
			continue
		}
		i++
	}
}

// ===== Parallel Kotlin Source Scanner (Rules 14, 15, 16) =====

type ktFileJob struct {
	moduleID string
	absPath  string
	relPath  string
}

func runKotlinAnalysis(
	jobs []ktFileJob,
	enabledRules map[string]bool,
	workers int,
) ([]Finding, int, error) {
	checkImports := enabledRules["unused-import"]
	checkBool := enabledRules["simplify-boolean-constant"]
	checkSpring := enabledRules["spring-config-smell"]
	if !checkImports && !checkBool && !checkSpring {
		return nil, len(jobs), nil
	}
	if workers <= 0 {
		workers = 8
	}
	if workers > len(jobs) && len(jobs) > 0 {
		workers = len(jobs)
	}

	var mu sync.Mutex
	var all []Finding
	ch := make(chan ktFileJob, len(jobs))
	for _, j := range jobs {
		ch <- j
	}
	close(ch)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var local []Finding
			for job := range ch {
				raw, err := os.ReadFile(job.absPath)
				if err != nil {
					continue
				}
				src := string(raw)
				lex := lexKotlin(src)
				code := filterCodeTokens(lex.tokens)

				if checkImports {
					local = append(local, checkUnusedImports(job, lex, code)...)
				}
				if checkBool {
					local = append(local, checkSimplifyBooleanConstant(job, code)...)
				}
				if checkSpring {
					local = append(local, checkSpringConfigSmells(job, lex.tokens, code)...)
				}
			}
			if len(local) > 0 {
				mu.Lock()
				all = append(all, local...)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return all, len(jobs), nil
}

func filterCodeTokens(tokens []ktToken) []ktToken {
	out := make([]ktToken, 0, len(tokens))
	for _, t := range tokens {
		if t.kind == ktComment || t.kind == ktKDoc || t.kind == ktNewline {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ===== Rule 14: unused-import =====

type ktImport struct {
	fqn      string
	name     string // simple name or alias
	alias    string
	wildcard bool
	line     int
}

func checkUnusedImports(job ktFileJob, lex ktLexResult, code []ktToken) []Finding {
	if len(code) == 0 {
		return nil
	}
	n := len(code)
	i := 0
	used := make(map[string]bool, len(lex.templateIdents)+len(lex.kdocIdents)+64)
	for k := range lex.templateIdents {
		used[k] = true
	}
	for k := range lex.kdocIdents {
		used[k] = true
	}
	fileSuppressed := false

	// 1. Scan leading @file:... annotations (idents here count as USED!)
	for i < n && code[i].kind == ktOp && code[i].val == "@" {
		if i+2 < n && code[i+1].kind == ktIdent && code[i+1].val == "file" && code[i+2].kind == ktOp && code[i+2].val == ":" {
			i += 3
			// Handle @file:[...] or @file:Annotation(...)
			if i < n && code[i].kind == ktOp && code[i].val == "[" {
				depth := 1
				i++
				for i < n && depth > 0 {
					if code[i].kind == ktOp && code[i].val == "[" {
						depth++
					} else if code[i].kind == ktOp && code[i].val == "]" {
						depth--
					} else if code[i].kind == ktIdent {
						used[code[i].val] = true
					}
					i++
				}
			} else if i < n && code[i].kind == ktIdent {
				annName := code[i].val
				used[annName] = true
				i++
				for i+1 < n && code[i].kind == ktOp && code[i].val == "." && code[i+1].kind == ktIdent {
					used[code[i+1].val] = true
					i += 2
				}
				if i < n && code[i].kind == ktOp && code[i].val == "(" {
					depth := 1
					i++
					for i < n && depth > 0 {
						if code[i].kind == ktOp && code[i].val == "(" {
							depth++
						} else if code[i].kind == ktOp && code[i].val == ")" {
							depth--
						} else if code[i].kind == ktIdent {
							used[code[i].val] = true
						} else if code[i].kind == ktString && annName == "Suppress" {
							s := strings.ToUpper(code[i].val)
							if s == "UNUSED_IMPORT" || s == "UNUSED" || s == "ALL" {
								fileSuppressed = true
							}
						}
						i++
					}
				}
			}
		} else {
			break
		}
	}
	if fileSuppressed {
		return nil
	}

	// 2. Skip package header
	if i < n && code[i].kind == ktIdent && code[i].val == "package" {
		pkgLine := code[i].line
		i++
		for i < n && code[i].line == pkgLine {
			if code[i].kind == ktOp && code[i].val == ";" {
				i++
				break
			}
			i++
		}
	}

	// 3. Parse import list
	var imports []ktImport
	for i < n && code[i].kind == ktIdent && code[i].val == "import" {
		impLine := code[i].line
		i++
		var parts []string
		wildcard := false
		alias := ""
		for i < n {
			if code[i].kind == ktOp && code[i].val == ";" {
				i++
				break
			}
			if code[i].line != impLine && code[i].val != "." && code[i].val != "as" {
				break
			}
			if code[i].kind == ktIdent && code[i].val == "as" && i+1 < n && code[i+1].kind == ktIdent {
				alias = code[i+1].val
				i += 2
				continue
			}
			if code[i].kind == ktOp && code[i].val == "*" {
				wildcard = true
				i++
				continue
			}
			if code[i].kind == ktOp && code[i].val == "." {
				i++
				continue
			}
			if code[i].kind == ktIdent {
				parts = append(parts, code[i].val)
				i++
				continue
			}
			break
		}
		if len(parts) > 0 {
			fqn := strings.Join(parts, ".")
			simple := parts[len(parts)-1]
			if alias != "" {
				simple = alias
			}
			imports = append(imports, ktImport{
				fqn:      fqn,
				name:     simple,
				alias:    alias,
				wildcard: wildcard,
				line:     impLine,
			})
		}
	}
	if len(imports) == 0 {
		return nil
	}

	// 4. Collect all remaining code identifiers
	for ; i < n; i++ {
		if code[i].kind == ktIdent {
			used[code[i].val] = true
		}
	}

	var out []Finding
	seen := make(map[string]bool, len(imports))
	for _, imp := range imports {
		if imp.wildcard {
			continue
		}
		key := imp.fqn + " as " + imp.alias
		if seen[key] {
			out = append(out, Finding{
				Rule:     "unused-import",
				Severity: SeverityWarning,
				Engine:   EngineKotlin,
				Module:   job.moduleID,
				File:     job.relPath,
				Line:     imp.line,
				Symbol:   imp.fqn,
				Message:  fmt.Sprintf("Duplicate import '%s'", imp.fqn),
			})
			continue
		}
		seen[key] = true

		if implicitKotlinOperators[imp.name] {
			continue
		}
		if !used[imp.name] {
			msg := fmt.Sprintf("Unused import '%s'", imp.fqn)
			if imp.alias != "" {
				msg = fmt.Sprintf("Unused import '%s as %s'", imp.fqn, imp.alias)
			}
			out = append(out, Finding{
				Rule:     "unused-import",
				Severity: SeverityWarning,
				Engine:   EngineKotlin,
				Module:   job.moduleID,
				File:     job.relPath,
				Line:     imp.line,
				Symbol:   imp.fqn,
				Message:  msg,
			})
		}
	}
	return out
}

// ===== Rule 15: simplify-boolean-constant =====

func checkSimplifyBooleanConstant(job ktFileJob, code []ktToken) []Finding {
	// Pre-scan explicit `: Boolean` vs `: Boolean?` declarations in this file.
	// Only treat an identifier as provably non-null Boolean if every explicit type annotation for it in the file is non-null `: Boolean`.
	nonNullBoolVars := make(map[string]bool)
	nullableBoolVars := make(map[string]bool)
	for i := 0; i+2 < len(code); i++ {
		if code[i].kind == ktIdent && code[i+1].kind == ktOp && code[i+1].val == ":" && code[i+2].kind == ktIdent && code[i+2].val == "Boolean" {
			name := code[i].val
			if i+3 < len(code) && code[i+3].kind == ktOp && code[i+3].val == "?" {
				nullableBoolVars[name] = true
			} else {
				nonNullBoolVars[name] = true
			}
		}
	}
	for k := range nullableBoolVars {
		delete(nonNullBoolVars, k)
	}

	var out []Finding
	for i := 1; i+1 < len(code); i++ {
		tok := code[i]
		if tok.kind != ktOp || (tok.val != "==" && tok.val != "!=") {
			continue
		}
		rhs := code[i+1]
		if rhs.kind != ktIdent || (rhs.val != "true" && rhs.val != "false") {
			continue
		}
		// Ensure RHS is just the literal (not `true.toString()` or similar)
		if i+2 < len(code) && code[i+2].kind == ktOp && (code[i+2].val == "." || code[i+2].val == "?.") {
			continue
		}

		// Find LHS expression start
		lhsStart := findLHSStart(code, i-1)
		if lhsStart < 0 || lhsStart >= i {
			continue
		}
		lhs := code[lhsStart:i]
		if !isProvablyNonNullBoolExpr(lhs, nonNullBoolVars) {
			continue
		}

		suggestion := "boolean expression"
		if (tok.val == "==" && rhs.val == "true") || (tok.val == "!=" && rhs.val == "false") {
			suggestion = "remove redundant '" + tok.val + " " + rhs.val + "'"
		} else {
			suggestion = "use '!' negation instead of '" + tok.val + " " + rhs.val + "'"
		}
		lhsText := joinTokensCompact(lhs)
		out = append(out, Finding{
			Rule:     "simplify-boolean-constant",
			Severity: SeverityInfo,
			Engine:   EngineKotlin,
			Module:   job.moduleID,
			File:     job.relPath,
			Line:     tok.line,
			Symbol:   lhsText,
			Message:  fmt.Sprintf("Boolean comparison '%s %s %s' can be simplified (%s)", lhsText, tok.val, rhs.val, suggestion),
		})
	}
	return out
}

func findLHSStart(code []ktToken, end int) int {
	if end < 0 {
		return -1
	}
	i := end
	parenDepth := 0
	bracketDepth := 0
	for i >= 0 {
		t := code[i]
		if t.kind == ktOp {
			switch t.val {
			case ")":
				parenDepth++
				i--
				continue
			case "(":
				if parenDepth == 0 {
					return i + 1
				}
				parenDepth--
				i--
				continue
			case "]":
				bracketDepth++
				i--
				continue
			case "[":
				if bracketDepth == 0 {
					return i + 1
				}
				bracketDepth--
				i--
				continue
			}
		}
		if parenDepth > 0 || bracketDepth > 0 {
			i--
			continue
		}
		if t.kind == ktOp {
			switch t.val {
			case ".", "?.", "!", "!!":
				i--
				continue
			default:
				return i + 1
			}
		}
		if t.kind == ktIdent {
			switch t.val {
			case "return", "if", "while", "when", "else", "val", "var", "in", "is", "as", "throw":
				return i + 1
			}
			// Two adjacent idents without operator (e.g. `return x` already stopped, or previous statement ended)
			if i < end && code[i+1].kind == ktIdent {
				return i + 1
			}
			i--
			continue
		}
		return i + 1
	}
	return 0
}

func isProvablyNonNullBoolExpr(lhs []ktToken, nonNullBoolVars map[string]bool) bool {
	if len(lhs) == 0 {
		return false
	}
	// Never flag if any safe-call (?.) or elvis (?:) appears anywhere in LHS
	for _, t := range lhs {
		if t.kind == ktOp && (t.val == "?." || t.val == "?:") {
			return false
		}
	}
	// 1. Boolean literal
	if len(lhs) == 1 && lhs[0].kind == ktIdent && (lhs[0].val == "true" || lhs[0].val == "false") {
		return true
	}
	// 2. Logical negation `!expr`
	if lhs[0].kind == ktOp && lhs[0].val == "!" {
		return true
	}
	// 3. Single known non-null `: Boolean` variable/param
	if len(lhs) == 1 && lhs[0].kind == ktIdent && nonNullBoolVars[lhs[0].val] {
		return true
	}
	// 4. Parenthesized boolean/comparison expression: (a > b), (x is Foo), (x in list)
	if len(lhs) >= 3 && lhs[0].kind == ktOp && lhs[0].val == "(" && lhs[len(lhs)-1].kind == ktOp && lhs[len(lhs)-1].val == ")" {
		depth := 0
		for _, t := range lhs[1 : len(lhs)-1] {
			if t.kind == ktOp && t.val == "(" {
				depth++
			} else if t.kind == ktOp && t.val == ")" {
				depth--
			} else if depth == 0 {
				if t.kind == ktOp && (t.val == "<" || t.val == ">" || t.val == "<=" || t.val == ">=" ||
					t.val == "==" || t.val == "!=" || t.val == "===" || t.val == "!==" || t.val == "&&" || t.val == "||") {
					return true
				}
				if t.kind == ktIdent && (t.val == "is" || t.val == "in") {
					return true
				}
			}
		}
	}
	// 5. Ends with guaranteed non-null boolean method call `.isEmpty()`, `.contains(...)`, etc.
	if len(lhs) >= 4 && lhs[len(lhs)-1].kind == ktOp && lhs[len(lhs)-1].val == ")" {
		// Find matching '(' for final ')'
		depth := 0
		openIdx := -1
		for k := len(lhs) - 1; k >= 0; k-- {
			if lhs[k].kind == ktOp && lhs[k].val == ")" {
				depth++
			} else if lhs[k].kind == ktOp && lhs[k].val == "(" {
				depth--
				if depth == 0 {
					openIdx = k
					break
				}
			}
		}
		if openIdx >= 2 && lhs[openIdx-1].kind == ktIdent && lhs[openIdx-2].kind == ktOp && lhs[openIdx-2].val == "." {
			if guaranteedNonNullBoolMethods[lhs[openIdx-1].val] {
				return true
			}
		}
	}
	return false
}

func joinTokensCompact(toks []ktToken) string {
	var sb strings.Builder
	for i, t := range toks {
		if i > 0 && t.kind == ktIdent && toks[i-1].kind == ktIdent {
			sb.WriteByte(' ')
		}
		sb.WriteString(t.val)
	}
	s := sb.String()
	if len(s) > 60 {
		return s[:57] + "..."
	}
	return s
}

// ===== Rule 16: spring-config-smell =====

func checkSpringConfigSmells(job ktFileJob, rawTokens, code []ktToken) []Finding {
	var out []Finding
	n := len(code)

	// Skip import header for SimpleClientHttpRequestFactory check
	bodyStart := 0
	for bodyStart < n {
		if code[bodyStart].kind == ktIdent && (code[bodyStart].val == "package" || code[bodyStart].val == "import") {
			ln := code[bodyStart].line
			bodyStart++
			for bodyStart < n && code[bodyStart].line == ln {
				bodyStart++
			}
			continue
		}
		if code[bodyStart].kind == ktOp && code[bodyStart].val == "@" &&
			bodyStart+2 < n && code[bodyStart+1].val == "file" && code[bodyStart+2].val == ":" {
			bodyStart += 3
			if bodyStart < n && code[bodyStart].kind == ktIdent {
				bodyStart++
			}
			if bodyStart < n && code[bodyStart].val == "(" {
				bodyStart = skipBalanced(code, bodyStart, "(", ")")
			}
			continue
		}
		break
	}

	// A, B, C over code tokens
	for i := bodyStart; i < n; i++ {
		t := code[i]

		// A. Plain @Value on constructor/property `val` or `var` (instead of @param:Value)
		if t.kind == ktOp && t.val == "@" && i+1 < n && code[i+1].kind == ktIdent && code[i+1].val == "Value" {
			j := i + 2
			if j < n && code[j].kind == ktOp && code[j].val == "(" {
				j = skipBalanced(code, j, "(", ")")
			}
			// Skip optional modifiers/other annotations before val/var
			for j < n {
				if code[j].kind == ktIdent && (code[j].val == "private" || code[j].val == "internal" ||
					code[j].val == "protected" || code[j].val == "public" || code[j].val == "override" ||
					code[j].val == "open" || code[j].val == "final") {
					j++
					continue
				}
				break
			}
			if j < n && code[j].kind == ktIdent && (code[j].val == "val" || code[j].val == "var") {
				propName := ""
				if j+1 < n && code[j+1].kind == ktIdent {
					propName = code[j+1].val
				}
				out = append(out, Finding{
					Rule:     "spring-config-smell",
					Severity: SeverityWarning,
					Engine:   EngineKotlin,
					Module:   job.moduleID,
					File:     job.relPath,
					Line:     t.line,
					Symbol:   "@Value:" + propName,
					Message:  fmt.Sprintf("Plain @Value on Kotlin property '%s'; use @param:Value for constructor injection", propName),
				})
			}
		}

		// B. @Configuration without proxyBeanMethods = false
		if t.kind == ktOp && t.val == "@" && i+1 < n && code[i+1].kind == ktIdent && code[i+1].val == "Configuration" {
			hasProxySetting := false
			j := i + 2
			if j < n && code[j].kind == ktOp && code[j].val == "(" {
				endParen := skipBalanced(code, j, "(", ")")
				for k := j + 1; k < endParen-1; k++ {
					if code[k].kind == ktIdent && code[k].val == "proxyBeanMethods" {
						hasProxySetting = true
						break
					}
				}
				j = endParen
			}
			if !hasProxySetting {
				// Find class name and check if @Bean methods in this class call each other directly
				className, callsSiblingBean := inspectConfigurationClass(code, j)
				if !callsSiblingBean {
					sym := className
					if sym == "" {
						sym = "@Configuration"
					}
					out = append(out, Finding{
						Rule:     "spring-config-smell",
						Severity: SeverityWarning,
						Engine:   EngineKotlin,
						Module:   job.moduleID,
						File:     job.relPath,
						Line:     t.line,
						Symbol:   sym,
						Message:  "@Configuration without proxyBeanMethods = false adds unnecessary CGLIB proxying",
					})
				}
			}
		}

		// C. SimpleClientHttpRequestFactory (flag constructor call or sole reference; avoid double-reporting return type + ctor)
		if t.kind == ktIdent && t.val == "SimpleClientHttpRequestFactory" {
			isCtor := i+1 < n && code[i+1].kind == ktOp && code[i+1].val == "("
			isReturnOrTypeOnly := i > 0 && code[i-1].kind == ktOp && code[i-1].val == ":"
			if isCtor || !isReturnOrTypeOnly {
				out = append(out, Finding{
					Rule:     "spring-config-smell",
					Severity: SeverityWarning,
					Engine:   EngineKotlin,
					Module:   job.moduleID,
					File:     job.relPath,
					Line:     t.line,
					Symbol:   "SimpleClientHttpRequestFactory",
					Message:  "Avoid legacy SimpleClientHttpRequestFactory; prefer JdkClientHttpRequestFactory",
				})
			}
		}
	}

	// D. Empty catch blocks without comment (uses rawTokens so comments inside `{ ... }` suppress!)
	rn := len(rawTokens)
	for i := 0; i < rn; i++ {
		if rawTokens[i].kind != ktIdent || rawTokens[i].val != "catch" {
			continue
		}
		catchLine := rawTokens[i].line
		j := nextRawNonWS(rawTokens, i+1)
		if j >= rn || rawTokens[j].kind != ktOp || rawTokens[j].val != "(" {
			continue
		}
		j = skipBalancedRaw(rawTokens, j, "(", ")")
		j = nextRawNonWS(rawTokens, j)
		if j >= rn || rawTokens[j].kind != ktOp || rawTokens[j].val != "{" {
			continue
		}
		// Check everything between '{' and matching '}'
		k := j + 1
		hasCodeOrComment := false
		for k < rn {
			if rawTokens[k].kind == ktNewline {
				k++
				continue
			}
			if rawTokens[k].kind == ktOp && rawTokens[k].val == "}" {
				break
			}
			hasCodeOrComment = true
			break
		}
		if k < rn && !hasCodeOrComment {
			out = append(out, Finding{
				Rule:     "spring-config-smell",
				Severity: SeverityWarning,
				Engine:   EngineKotlin,
				Module:   job.moduleID,
				File:     job.relPath,
				Line:     catchLine,
				Symbol:   "catch",
				Message:  "Empty catch block without a comment explaining why the exception is ignored",
			})
		}
	}

	return out
}

func inspectConfigurationClass(code []ktToken, start int) (string, bool) {
	n := len(code)
	// Walk forward to `class <Name>` and its `{ ... }` body
	className := ""
	i := start
	for i < n && i < start+80 {
		if code[i].kind == ktIdent && code[i].val == "class" && i+1 < n && code[i+1].kind == ktIdent {
			className = code[i+1].val
			i += 2
			break
		}
		i++
	}
	if className == "" {
		return "", false
	}
	for i < n && !(code[i].kind == ktOp && code[i].val == "{") {
		if code[i].kind == ktOp && code[i].val == "(" {
			i = skipBalanced(code, i, "(", ")")
			continue
		}
		i++
	}
	if i >= n {
		return className, false
	}
	bodyEnd := skipBalanced(code, i, "{", "}")
	// Collect @Bean method names declared inside this class body
	beanMethods := make(map[string]bool)
	for k := i + 1; k < bodyEnd-2; k++ {
		if code[k].kind == ktOp && code[k].val == "@" && code[k+1].kind == ktIdent && code[k+1].val == "Bean" {
			m := k + 2
			for m < bodyEnd && m < k+30 {
				if code[m].kind == ktIdent && code[m].val == "fun" && m+1 < bodyEnd && code[m+1].kind == ktIdent {
					beanMethods[code[m+1].val] = true
					break
				}
				m++
			}
		}
	}
	if len(beanMethods) < 2 {
		return className, false
	}
	// Check if any @Bean method name is called inside the class body (not preceded by `fun` or `.`)
	for k := i + 1; k < bodyEnd-1; k++ {
		if code[k].kind == ktIdent && beanMethods[code[k].val] && code[k+1].kind == ktOp && code[k+1].val == "(" {
			if k > 0 && (code[k-1].val == "fun" || code[k-1].val == ".") {
				continue
			}
			return className, true
		}
	}
	return className, false
}

func skipBalanced(code []ktToken, openIdx int, openStr, closeStr string) int {
	depth := 0
	for i := openIdx; i < len(code); i++ {
		if code[i].kind == ktOp && code[i].val == openStr {
			depth++
		} else if code[i].kind == ktOp && code[i].val == closeStr {
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(code)
}

func skipBalancedRaw(toks []ktToken, openIdx int, openStr, closeStr string) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind == ktOp && toks[i].val == openStr {
			depth++
		} else if toks[i].kind == ktOp && toks[i].val == closeStr {
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(toks)
}

func nextRawNonWS(toks []ktToken, start int) int {
	for i := start; i < len(toks); i++ {
		if toks[i].kind != ktNewline && toks[i].kind != ktComment && toks[i].kind != ktKDoc {
			return i
		}
	}
	return len(toks)
}

// ===== Helper: inspect source file for inline fun / @Suppress post-filtering =====

type sourceFileCache struct {
	mu    sync.Mutex
	lines map[string][]string
}

func newSourceFileCache() *sourceFileCache {
	return &sourceFileCache{lines: make(map[string][]string)}
}

func (c *sourceFileCache) getLines(absPath string) []string {
	c.mu.Lock()
	if ls, ok := c.lines[absPath]; ok {
		c.mu.Unlock()
		return ls
	}
	c.mu.Unlock()

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil
	}
	ls := strings.Split(string(raw), "\n")
	c.mu.Lock()
	c.lines[absPath] = ls
	c.mu.Unlock()
	return ls
}

var reKotlinInlineOrOp = regexp.MustCompile(`\b(?:inline|operator|infix)\s+fun\b|\bconst\s+val\b`)

// isSourceSuppressedOrInline checks a small window around line (1-based) in absPath for
// Kotlin `inline fun`/`operator fun`/`infix fun`/`const val` (for unused-symbol) or `@Suppress` annotations.
func (c *sourceFileCache) isSourceSuppressedOrInline(absPath string, line int, rule, symbol string) bool {
	if absPath == "" {
		return false
	}
	ls := c.getLines(absPath)
	if len(ls) == 0 {
		return false
	}
	// Check file-level @file:Suppress in first 15 lines
	limit := min(15, len(ls))
	for i := 0; i < limit; i++ {
		if strings.Contains(ls[i], "@file:Suppress") && matchesSuppress(ls[i], rule) {
			return true
		}
	}
	// SOURCE-retention KSP/Riss OpenAPI document descriptors (not visible in .class bytecode)
	if rule == "unused-symbol" {
		for i := 0; i < min(len(ls), 40); i++ {
			if strings.Contains(ls[i], "@RissDocument") || strings.Contains(ls[i], "@RissSecurityScheme") {
				return true
			}
		}
	}
	if line <= 0 || line > len(ls) {
		return false
	}
	start := max(0, line-4)
	end := min(len(ls), line+1)
	for i := start; i < end; i++ {
		if strings.Contains(ls[i], "@Suppress") && matchesSuppress(ls[i], rule) {
			return true
		}
	}
	if rule == "unused-symbol" {
		memberName := symbol
		if dot := strings.LastIndexByte(memberName, '.'); dot >= 0 {
			memberName = memberName[dot+1:]
		}
		scanStart := max(0, line-35)
		for i := scanStart; i < end; i++ {
			if reKotlinInlineOrOp.MatchString(ls[i]) && (memberName == "" || strings.Contains(ls[i], memberName)) {
				return true
			}
		}
	}
	return false
}

func matchesSuppress(line, rule string) bool {
	up := strings.ToUpper(line)
	if strings.Contains(up, `"`+strings.ToUpper(rule)+`"`) || strings.Contains(up, `"ALL"`) {
		return true
	}
	switch rule {
	case "unused-symbol", "unused-injected-dependency", "unused-call-variable":
		return strings.Contains(up, `"UNUSED"`) || strings.Contains(up, `"UNUSED_VARIABLE"`)
	case "array-in-data-class":
		return strings.Contains(up, `"ARRAY_IN_DATA_CLASS"`)
	case "unused-import":
		return strings.Contains(up, `"UNUSED_IMPORT"`)
	}
	return false
}
