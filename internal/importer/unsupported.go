package importer

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	reDepCall    = regexp.MustCompile(`^"?([a-zA-Z][a-zA-Z0-9]*)"?\(`)
	rePluginCall = regexp.MustCompile(`(?:id\(\s*"([^"]+)"|alias\(\s*libs\.plugins\.([a-zA-Z0-9_.]+)|kotlin\(\s*"([^"]+)"|` + "`([a-z-]+)`)")
	reTaskCall   = regexp.MustCompile(`(?m)^\s*(?:val\s+\w+\s*=\s*|val\s+\w+\s+by\s+)?(tasks\.(?:register|named|withType)(?:<[^>]*>)?\([^)]*\)|tasks\.\w+(?:\s*\{|\.)|sourceSets[.{ ]|configurations\.\w+\(|jmh\s*\{|mavenPublishing\s*\{)`)
)

var reSetCall = regexp.MustCompile(`(?m)^\s*(\w+)\.(?:set|addAll|put|putAll)\(`)

// The settings of Vev's tasks the importer reads.
var vevSettings = map[string]bool{
	"packageName": true, "className": true, "migrations": true, "ignoredTables": true, "schemas": true,
	"packagePrefixes": true, "tenantBinders": true, "classes": true, "manifests": true, "report": true,
}

// Plugins whose work Smie does itself.
var knownPlugins = map[string]bool{
	"java": true, "java-library": true, "base": true, "jvm": true, "plugin.spring": true,
	"no.reai.settings": true, "no.reai.jvm": true, "image-resource-check": true, "quiz-data-compilation": true,
	"eteo.jvm-conventions": true, "eteo.vev-conventions": true, "org.springframework.boot": true,
	"org.jetbrains.kotlin.jvm": true, "org.jetbrains.kotlin.plugin.spring": true, "com.google.devtools.ksp": true,
	"no.beint.vev": true, "no.beint.thim": true, "no.beint.thim.settings": true, "no.beint.riss": true,
	"no.beint.riss.validation": true, "no.beint.pgway": true,
	"kotlin.jvm": true, "kotlin.spring": true, "kotlin.plugin.spring": true, "ksp": true, "vev": true, "thim": true,
	"riss": true, "riss.validation": true, "pgway": true, "spring.boot": true,
}

// Task configuration the importer reads, or that only wires Gradle's own tasks together.
var knownTasks = []string{
	"generateVev", "verifyVevTableUsage", "verifyVevCallGraph", "verifyVevUsage", "generateGraphql", "compileMcpCatalog",
	"VerifyAgentsApiLinks", "verifyAgentsApiLinks", "bootRun", "writeDevLaunch", "printReleaseVersion", "useJUnitPlatform",
}

// unsupported lists what a build file asks for that the generated smie.toml does not do. Without this list a migration
// looks complete while a check, a generated file or a dependency is missing.
func unsupported(file, text string) []string {
	var out []string
	add := func(format string, args ...any) {
		msg := file + ": " + fmt.Sprintf(format, args...)
		for _, seen := range out {
			if seen == msg {
				return
			}
		}
		out = append(out, msg)
	}
	text = reLineComment.ReplaceAllString(text, "")

	if block := extractBlock(text, "plugins"); block != "" {
		for _, line := range strings.Split(block, "\n") {
			if strings.Contains(line, "apply false") {
				continue
			}
			for _, m := range rePluginCall.FindAllStringSubmatch(line, -1) {
				if name := m[1] + m[2] + m[3] + m[4]; !knownPlugins[name] {
					add("plugin %s", name)
				}
			}
		}
	}

	for rest := text; ; {
		i := strings.Index(rest, "dependencies {")
		if i < 0 {
			break
		}
		end := findMatchingBrace(rest, i+len("dependencies "))
		if end < 0 {
			break
		}
		block := rest[i+len("dependencies {") : end]
		rest = rest[end:]
		if stripped := stripConstraintsBlock(block); stripped != block {
			i := strings.Index(block, "constraints")
			c := block[i:]
			if end := findMatchingBrace(c, strings.IndexByte(c, '{')); end > 0 {
				c = c[:end+1]
			}
			add("dependency %s", strings.Join(strings.Fields(c), " "))
			block = stripped
		}
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			m := reDepCall.FindStringSubmatch(line)
			if m == nil {
				if strings.HasPrefix(line, "for ") {
					add("dependencies added in a loop: %s", line)
				}
				continue
			}
			switch {
			case m[1] == "exclude", m[1] == "because", strings.Contains(line, "SpringBootPlugin.BOM_COORDINATES"), rePlatformDep.MatchString(line) && !strings.Contains(line, "$"):
			case strings.Contains(line, "$"):
				add("dependency with a computed name: %s", line)
			case reProjDep.MatchString(line), reLibDep.MatchString(line), reStrDep.MatchString(line), reAddDep.MatchString(line):
			default:
				add("dependency %s", line)
			}
		}
	}

	for _, task := range []string{"generateVev", "verifyVevTableUsage", "verifyVevCallGraph", "verifyVevUsage"} {
		for _, block := range []string{extractBlock(text, task), extractNamedTaskBlock(text, task)} {
			for _, m := range reSetCall.FindAllStringSubmatch(block, -1) {
				if !vevSettings[m[1]] {
					add("%s setting %s", task, m[1])
				}
			}
		}
	}

	for _, m := range reTaskCall.FindAllStringSubmatchIndex(text, -1) {
		call := strings.Join(strings.Fields(strings.TrimRight(text[m[2]:m[3]], "{. ")), " ")
		body := ""
		if open := strings.IndexByte(text[m[3]-1:], '{'); open >= 0 && open < 80 {
			if end := findMatchingBrace(text, m[3]-1+open); end > 0 {
				body = text[m[3]-1+open : end]
			}
		}
		known := false
		for _, t := range knownTasks {
			known = known || strings.Contains(call, t) || (strings.Contains(body, t) && t != "useJUnitPlatform")
		}
		if fields := strings.Fields(strings.Trim(body, "{} \n")); len(fields) == 1 && fields[0] == "useJUnitPlatform()" {
			known = true
		}
		if !known {
			add("build logic: %s", call)
		}
	}
	return out
}
