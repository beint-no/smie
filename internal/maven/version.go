package maven

import "strings"

// CompareVersions orders versions the way Gradle does: numeric parts beat qualifiers, a qualifier such as
// "-RC1" sorts below the plain release, and an extra numeric part sorts above.
func CompareVersions(a, b string) int {
	if a == b {
		return 0
	}
	pa, pb := splitVersion(a), splitVersion(b)
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if c := compareVersionPart(pa[i], pb[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(pa) > len(pb):
		if isNumber(pa[len(pb)]) {
			return 1
		}
		return -1
	case len(pa) < len(pb):
		if isNumber(pb[len(pa)]) {
			return -1
		}
		return 1
	}
	return 0
}

func compareVersionPart(a, b string) int {
	if a == b {
		return 0
	}
	na, nb := isNumber(a), isNumber(b)
	switch {
	case na && nb:
		a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
		if len(a) != len(b) {
			return sign(len(a) - len(b))
		}
		return strings.Compare(a, b)
	case na:
		return 1
	case nb:
		return -1
	}
	if ra, rb := qualifierRank(a), qualifierRank(b); ra != rb {
		return sign(ra - rb)
	}
	return strings.Compare(a, b)
}

func qualifierRank(q string) int {
	switch strings.ToLower(q) {
	case "dev":
		return -1
	case "rc":
		return 1
	case "snapshot":
		return 2
	case "final":
		return 3
	case "ga":
		return 4
	case "release":
		return 5
	case "sp":
		return 6
	}
	return 0
}

func sign(n int) int {
	if n < 0 {
		return -1
	}
	if n > 0 {
		return 1
	}
	return 0
}

func isNumber(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// splitVersion splits on separators and on digit/letter boundaries ("1.0rc2" -> 1, 0, rc, 2).
func splitVersion(v string) []string {
	var out []string
	start := 0
	flush := func(end int) {
		if end > start {
			out = append(out, v[start:end])
		}
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c == '.' || c == '-' || c == '_' || c == '+':
			flush(i)
			start = i + 1
		case i > start && isDigit(c) != isDigit(v[i-1]):
			flush(i)
			start = i
		}
	}
	flush(len(v))
	return out
}

// normalizeVersion turns a Maven version requirement into one concrete version. Ranges resolve to their lower
// bound (or the upper bound when open below), so resolution never depends on what was published today.
func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || !strings.ContainsAny(v, "[](),") {
		return v
	}
	first := v
	if i := strings.IndexAny(v[1:], "])"); i >= 0 {
		first = v[:i+2]
	}
	low, high, isRange := strings.Cut(strings.Trim(first, "[]()"), ",")
	if low = strings.TrimSpace(low); low != "" || !isRange {
		return low
	}
	return strings.TrimSpace(high)
}
