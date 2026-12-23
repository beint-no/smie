package importer

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	reLoop         = regexp.MustCompile(`for\s*\(\s*(\w+)\s+in\s+listOf\(([^)]*)\)\s*\)\s*\{`)
	reJVMArgs      = regexp.MustCompile(`(?s)jvmArgs\((.*?)\n?\s*\)`)
	reDirVal       = regexp.MustCompile(`(?m)^\s*val\s+(\w+)(?:\s*:\s*\w+)?\s*=[^"\n]*(?:\.dir|file)\("([^"]+)"\)`)
	reFileEnv      = regexp.MustCompile(`"(\w+)"\s+to\s+(\w+)\.file\("([^"]+)"\)\.asFile\.(absolutePath|readText\(\)|toURI\(\)\.toString\(\))`)
	reEnv          = regexp.MustCompile(`environment\(\s*"(\w+)"\s*,\s*"([^"$]*)"\s*\)`)
	reDevClasspath = regexp.MustCompile(`classpath\s*=\s*files\([^"\n]*\.dir\("([^"]+)"\)\)\s*\+\s*classpath`)
)

// expandLoops unrolls "for (x in listOf(...)) { ... }", which build files use for one dependency per platform.
func expandLoops(text string) string {
	for {
		m := reLoop.FindStringSubmatchIndex(text)
		if m == nil {
			return text
		}
		end := findMatchingBrace(text, m[1]-1)
		if end < 0 {
			return text
		}
		name, body := text[m[2]:m[3]], text[m[1]:end]
		var out strings.Builder
		for _, v := range reQuoted.FindAllStringSubmatch(text[m[4]:m[5]], -1) {
			out.WriteString(strings.NewReplacer("${"+name+"}", v[1], "$"+name, v[1]).Replace(body) + "\n")
		}
		text = text[:m[0]] + out.String() + text[end+1:]
	}
}

// writeDevTable converts Spring Boot's bootRun configuration and developmentOnly dependencies.
func writeDevTable(sb *strings.Builder, text string, deps []string) {
	run := extractNamedTaskBlock(text, "bootRun")
	var out strings.Builder
	if len(deps) > 0 {
		writeTomlList(&out, "deps", deps)
	}
	// The last bootRun block with arguments counts: a build file can configure the task more than once.
	var jvmArgs []string
	for _, m := range reJVMArgs.FindAllStringSubmatch(text, -1) {
		if strings.Contains(m[1], "-XX:") {
			for _, q := range reQuoted.FindAllStringSubmatch(m[1], -1) {
				switch q[1] {
				case "--enable-preview", "--enable-native-access=ALL-UNNAMED", "--illegal-native-access=deny": // always on
				default:
					jvmArgs = appendUnique(jvmArgs, q[1])
				}
			}
		}
	}
	if len(jvmArgs) > 0 {
		writeTomlList(&out, "jvm_args", jvmArgs)
	}
	if m := reDevClasspath.FindStringSubmatch(run); m != nil {
		writeTomlList(&out, "classpath", []string{"$ROOT/" + m[1]})
	}
	if strings.Contains(text, "workingDir = projectDir.parentFile") {
		out.WriteString("working_dir = \"$ROOT\"\n")
	}
	dirs := map[string]string{}
	for _, m := range reDirVal.FindAllStringSubmatch(text, -1) {
		dirs[m[1]] = m[2]
	}
	env := map[string]string{}
	for _, m := range reEnv.FindAllStringSubmatch(run, -1) {
		env[m[1]] = m[2]
	}
	for _, m := range reFileEnv.FindAllStringSubmatch(text, -1) {
		dir, ok := dirs[m[2]]
		if !ok {
			continue
		}
		path := "$ROOT/" + dir + "/" + m[3]
		switch m[4] {
		case "readText()":
			path = "@" + path
		case "toURI().toString()":
			path = "file:" + path
		}
		env[m[1]] = path
	}
	if len(env) > 0 {
		out.WriteString("\n[dev.env]\n")
		for _, k := range sortedKeys(env) {
			fmt.Fprintf(&out, "%s = %q\n", k, env[k])
		}
	}
	if out.Len() > 0 {
		sb.WriteString("\n[dev]\n" + out.String())
	}
}
