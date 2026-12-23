package analyzer

import (
	"fmt"
	"sort"
	"strings"
)

// Severity levels ordered from highest to lowest signal.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
	SeverityInfo    = "info"
)

const (
	EngineBytecode = "bytecode"
	EngineKotlin   = "kotlin"
)

type RuleMeta struct {
	ID          string `json:"rule"`
	Severity    string `json:"severity"`
	Engine      string `json:"engine"`
	Priority    int    `json:"-"` // lower = higher signal in --rank
	Description string `json:"description"`
}

// AllRules defines the complete built-in rule set in signal-priority order.
var AllRules = []RuleMeta{
	{ID: "security-self-invocation", Severity: SeverityError, Engine: EngineBytecode, Priority: 1, Description: "Same-class call bypassing Spring AOP @PreAuthorize / composed security guard"},
	{ID: "bigdecimal-double-constructor", Severity: SeverityError, Engine: EngineBytecode, Priority: 2, Description: "BigDecimal(double) constructor causes binary floating-point precision loss"},
	{ID: "unused-injected-dependency", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 3, Description: "Private final constructor-injected dependency on Spring bean is never read"},
	{ID: "duplicate-collection-arg", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 4, Description: "Duplicate constant key in mapOf/Map.of or value in setOf/Set.of"},
	{ID: "ignored-pure-return", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 5, Description: "Return value of pure immutable BigDecimal/String/java.time method is discarded"},
	{ID: "swallowed-interrupted-exception", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 6, Description: "Catch block for InterruptedException neither rethrows nor restores interrupt flag"},
	{ID: "virtual-thread-pinning", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 7, Description: "Blocking I/O, JDBC, HTTP, or sleep inside synchronized block/method"},
	{ID: "unclosed-resource", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 8, Description: "Locally created closeable I/O or JDBC resource never reaches close() or .use {}"},
	{ID: "boxed-reference-equality", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 9, Description: "Reference equality (===/==) comparing boxed numeric types (Integer, Long, BigDecimal, etc.)"},
	{ID: "equals-hashcode-mismatch", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 10, Description: "Class overrides equals(Object) without hashCode() or vice versa"},
	{ID: "array-in-data-class", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 11, Description: "Kotlin data class holds an array field with compiler-generated reference-identity equals/hashCode"},
	{ID: "unused-call-variable", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 12, Description: "Local variable initialized from a non-trivial method call is never read"},
	{ID: "spring-config-smell", Severity: SeverityWarning, Engine: EngineKotlin, Priority: 13, Description: "Spring/Kotlin config smell (@Value on constructor val, @Configuration proxyBeanMethods, SimpleClientHttpRequestFactory, empty catch)"},
	{ID: "unused-import", Severity: SeverityWarning, Engine: EngineKotlin, Priority: 14, Description: "Unused or duplicate Kotlin import (respecting KDoc links, string templates, aliases, and operators)"},
	{ID: "unused-symbol", Severity: SeverityWarning, Engine: EngineBytecode, Priority: 15, Description: "Cross-module bytecode reachability: unreferenced class, method, or private field"},
	{ID: "simplify-boolean-constant", Severity: SeverityInfo, Engine: EngineKotlin, Priority: 16, Description: "Redundant == true / == false / != true / != false on provably non-null Boolean"},
}

var RulesByID = func() map[string]RuleMeta {
	m := make(map[string]RuleMeta, len(AllRules))
	for _, r := range AllRules {
		m[r.ID] = r
	}
	return m
}()

func SeverityRank(sev string) int {
	switch sev {
	case SeverityError:
		return 3
	case SeverityWarning:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

type Finding struct {
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Engine   string `json:"engine"`
	Module   string `json:"module,omitempty"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Symbol   string `json:"symbol"`
	Message  string `json:"message"`
}

type Counts struct {
	Error   int `json:"error"`
	Warning int `json:"warning"`
	Info    int `json:"info"`
	Total   int `json:"total"`
}

type RuleSummary struct {
	Rule        string `json:"rule"`
	Severity    string `json:"severity"`
	Engine      string `json:"engine"`
	Count       int    `json:"count"`
	Description string `json:"description"`
}

type Report struct {
	OK                  bool          `json:"ok"`
	Root                string        `json:"root"`
	Mode                string        `json:"mode"` // "smie", "gradle", "classes"
	Cached              bool          `json:"cached,omitempty"`
	DurationMs          int64         `json:"duration_ms"`
	BytecodeMs          int64         `json:"bytecode_ms"`
	KotlinMs            int64         `json:"kotlin_ms"`
	ModulesAnalyzed     int           `json:"modules_analyzed"`
	ModulesWithoutClass int           `json:"modules_without_classes,omitempty"`
	ClassesAnalyzed     int           `json:"classes_analyzed"`
	KotlinFilesAnalyzed int           `json:"kotlin_files_analyzed"`
	Counts              Counts        `json:"counts"`
	ByRule              []RuleSummary `json:"by_rule"`
	Findings            []Finding     `json:"findings"`
}

// DiffKey identifies a finding across runs independent of line number shifts (matching run_inspect.py).
type DiffKey struct {
	Rule    string `json:"rule"`
	File    string `json:"file"`
	Symbol  string `json:"symbol"`
	Message string `json:"message"`
}

func (f Finding) DiffKey() DiffKey {
	return DiffKey{
		Rule:    f.Rule,
		File:    f.File,
		Symbol:  f.Symbol,
		Message: f.Message,
	}
}

type DiffRuleCount struct {
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Count    int    `json:"count"`
}

type DiffResult struct {
	AddedCount    int             `json:"added_count"`
	AddedUnique   int             `json:"added_unique"`
	RemovedCount  int             `json:"removed_count"`
	RemovedUnique int             `json:"removed_unique"`
	AddedByRule   []DiffRuleCount `json:"added_by_rule"`
	RemovedByRule []DiffRuleCount `json:"removed_by_rule"`
	Added         []Finding       `json:"added"`
	Removed       []Finding       `json:"removed"`
}

// Options configures a static analysis run.
type Options struct {
	Dir           string
	ForceGradle   bool
	ClassInputs   []string
	Modules       []string
	Subdirs       []string
	Rules         []string
	ExcludeRules  []string
	Jobs          int
	NoCache       bool
	NoBuild       bool
	FailOn        string // "error", "warning", "info", "none"
}

// ComputeDiff performs an exact multiset diff keyed by (rule, file, symbol, message) — not line number.
func ComputeDiff(prev, curr *Report) *DiffResult {
	prevCounts := make(map[DiffKey]int, len(prev.Findings))
	prevExamples := make(map[DiffKey][]Finding, len(prev.Findings))
	for _, f := range prev.Findings {
		k := f.DiffKey()
		prevCounts[k]++
		prevExamples[k] = append(prevExamples[k], f)
	}

	currCounts := make(map[DiffKey]int, len(curr.Findings))
	currExamples := make(map[DiffKey][]Finding, len(curr.Findings))
	for _, f := range curr.Findings {
		k := f.DiffKey()
		currCounts[k]++
		currExamples[k] = append(currExamples[k], f)
	}

	var added, removed []Finding
	addedUnique := 0
	removedUnique := 0

	for k, c := range currCounts {
		if delta := c - prevCounts[k]; delta > 0 {
			addedUnique++
			ex := currExamples[k]
			for i := 0; i < delta && i < len(ex); i++ {
				added = append(added, ex[i])
			}
		}
	}
	for k, p := range prevCounts {
		if delta := p - currCounts[k]; delta > 0 {
			removedUnique++
			ex := prevExamples[k]
			for i := 0; i < delta && i < len(ex); i++ {
				removed = append(removed, ex[i])
			}
		}
	}

	SortFindings(added)
	SortFindings(removed)

	return &DiffResult{
		AddedCount:    len(added),
		AddedUnique:   addedUnique,
		RemovedCount:  len(removed),
		RemovedUnique: removedUnique,
		AddedByRule:   groupDiffByRule(added),
		RemovedByRule: groupDiffByRule(removed),
		Added:         nonNilFindings(added),
		Removed:       nonNilFindings(removed),
	}
}

func groupDiffByRule(list []Finding) []DiffRuleCount {
	counts := make(map[string]int)
	for _, f := range list {
		counts[f.Rule]++
	}
	out := make([]DiffRuleCount, 0, len(counts))
	for r, n := range counts {
		meta := RulesByID[r]
		out = append(out, DiffRuleCount{Rule: r, Severity: meta.Severity, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if SeverityRank(out[i].Severity) != SeverityRank(out[j].Severity) {
			return SeverityRank(out[i].Severity) > SeverityRank(out[j].Severity)
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Rule < out[j].Rule
	})
	return out
}

func nonNilFindings(in []Finding) []Finding {
	if in == nil {
		return []Finding{}
	}
	return in
}

// SortFindings orders findings deterministically by severity (error -> warning -> info), rule priority, file, line, symbol, message.
func SortFindings(findings []Finding) {
	sort.Slice(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		sa, sb := SeverityRank(a.Severity), SeverityRank(b.Severity)
		if sa != sb {
			return sa > sb
		}
		pa, pb := RulesByID[a.Rule].Priority, RulesByID[b.Rule].Priority
		if pa != pb {
			return pa < pb
		}
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Symbol != b.Symbol {
			return a.Symbol < b.Symbol
		}
		return a.Message < b.Message
	})
}

// BuildSummaries computes Counts and ranked RuleSummary slices for a report.
func BuildSummaries(findings []Finding) (Counts, []RuleSummary) {
	var counts Counts
	byRule := make(map[string]int)
	for _, f := range findings {
		counts.Total++
		switch f.Severity {
		case SeverityError:
			counts.Error++
		case SeverityWarning:
			counts.Warning++
		case SeverityInfo:
			counts.Info++
		}
		byRule[f.Rule]++
	}
	var summaries []RuleSummary
	for _, meta := range AllRules {
		if n := byRule[meta.ID]; n > 0 {
			summaries = append(summaries, RuleSummary{
				Rule:        meta.ID,
				Severity:    meta.Severity,
				Engine:      meta.Engine,
				Count:       n,
				Description: meta.Description,
			})
		}
	}
	sort.Slice(summaries, func(i, j int) bool {
		sa, sb := SeverityRank(summaries[i].Severity), SeverityRank(summaries[j].Severity)
		if sa != sb {
			return sa > sb
		}
		pa, pb := RulesByID[summaries[i].Rule].Priority, RulesByID[summaries[j].Rule].Priority
		return pa < pb
	})
	if summaries == nil {
		summaries = []RuleSummary{}
	}
	return counts, summaries
}

// ShouldFail returns true if any finding meets or exceeds failOn ("error", "warning", "info", "none").
func ShouldFail(findings []Finding, failOn string) bool {
	minRank := 0
	switch strings.ToLower(strings.TrimSpace(failOn)) {
	case "", "none":
		return false
	case "error":
		minRank = SeverityRank(SeverityError)
	case "warning":
		minRank = SeverityRank(SeverityWarning)
	case "info":
		minRank = SeverityRank(SeverityInfo)
	default:
		return false
	}
	for _, f := range findings {
		if SeverityRank(f.Severity) >= minRank {
			return true
		}
	}
	return false
}

// ValidateRules verifies every rule name in rules exists in AllRules.
func ValidateRules(rules []string) error {
	var unknown []string
	for _, r := range rules {
		if _, ok := RulesByID[r]; !ok {
			unknown = append(unknown, r)
		}
	}
	if len(unknown) > 0 {
		var valid []string
		for _, meta := range AllRules {
			valid = append(valid, meta.ID)
		}
		return fmt.Errorf("unknown rule(s): %s (valid rules: %s)", strings.Join(unknown, ", "), strings.Join(valid, ", "))
	}
	return nil
}

// FormatRank renders the ranked summary table by severity and rule ID (highest-signal first).
func FormatRank(r *Report) string {
	var sb strings.Builder
	cacheNote := ""
	if r.Cached {
		cacheNote = ", cached"
	}
	fmt.Fprintf(&sb, "smie analyze [%s]: %d finding(s) (%d error, %d warning, %d info) across %d class(es), %d Kotlin file(s), %d module(s) in %dms (bytecode: %dms, kotlin: %dms%s)\n",
		r.Mode, r.Counts.Total, r.Counts.Error, r.Counts.Warning, r.Counts.Info,
		r.ClassesAnalyzed, r.KotlinFilesAnalyzed, r.ModulesAnalyzed,
		r.DurationMs, r.BytecodeMs, r.KotlinMs, cacheNote)
	if r.ModulesWithoutClass > 0 {
		fmt.Fprintf(&sb, "note: %d module(s) had no compiled classes (build first for full bytecode coverage)\n", r.ModulesWithoutClass)
	}
	if len(r.ByRule) == 0 {
		sb.WriteString("No findings.\n")
		return sb.String()
	}
	sb.WriteString("\n")
	fmt.Fprintf(&sb, "%-8s  %5s  %-32s  %-8s  %s\n", "SEVERITY", "COUNT", "RULE", "ENGINE", "DESCRIPTION")
	fmt.Fprintf(&sb, "%-8s  %5s  %-32s  %-8s  %s\n", "--------", "-----", "--------------------------------", "--------", "-----------")
	for _, s := range r.ByRule {
		fmt.Fprintf(&sb, "%-8s  %5d  %-32s  %-8s  %s\n", s.Severity, s.Count, s.Rule, s.Engine, s.Description)
	}
	return sb.String()
}

// FormatHuman renders detailed human- and agent-readable findings output.
func FormatHuman(r *Report) string {
	var sb strings.Builder
	for _, f := range r.Findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Fprintf(&sb, "[%s] %s  %s  (%s)\n  %s\n", f.Severity, f.Rule, loc, f.Symbol, f.Message)
	}
	if len(r.Findings) > 0 {
		sb.WriteString("\n")
	}
	sb.WriteString(FormatRank(r))
	return sb.String()
}

// FormatDiff renders the multiset diff report cleanly.
func FormatDiff(d *DiffResult, curr *Report) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Added: %d (%d distinct), Removed: %d (%d distinct)  [current total: %d across %d classes, %d Kotlin files in %dms]\n",
		d.AddedCount, d.AddedUnique, d.RemovedCount, d.RemovedUnique,
		curr.Counts.Total, curr.ClassesAnalyzed, curr.KotlinFilesAnalyzed, curr.DurationMs)
	if len(d.AddedByRule) > 0 {
		sb.WriteString("\n=== NEW FINDINGS BY RULE ===\n")
		for _, rc := range d.AddedByRule {
			fmt.Fprintf(&sb, "  %-8s %5d  %s\n", rc.Severity, rc.Count, rc.Rule)
		}
		sb.WriteString("\n=== NEW FINDINGS ===\n")
		for _, f := range d.Added {
			loc := f.File
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.File, f.Line)
			}
			fmt.Fprintf(&sb, "[%s] %s  %s  (%s)\n  %s\n", f.Severity, f.Rule, loc, f.Symbol, f.Message)
		}
	}
	if len(d.RemovedByRule) > 0 {
		sb.WriteString("\n=== RESOLVED FINDINGS BY RULE ===\n")
		for _, rc := range d.RemovedByRule {
			fmt.Fprintf(&sb, "  %-8s %5d  %s\n", rc.Severity, rc.Count, rc.Rule)
		}
	}
	return sb.String()
}
