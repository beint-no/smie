package importer

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/beint-no/smie/internal/config"
)

var (
	reInclude     = regexp.MustCompile(`include\(([^)]+)\)`)
	reQuoted      = regexp.MustCompile(`"([^"]+)"`)
	reJavaLang    = regexp.MustCompile(`JavaLanguageVersion\.of\(\s*(\d+)\s*\)`)
	reProjDep     = regexp.MustCompile(`(implementation|api|testImplementation|testApi)\(\s*project\(\s*"([^"]+)"\s*\)\s*\)`)
	reLibDep      = regexp.MustCompile(`(implementation|api|testImplementation|testApi|compileOnly|runtimeOnly)\(\s*libs\.([a-zA-Z0-9_.]+)\s*\)`)
	reStrDep      = regexp.MustCompile(`(implementation|api|testImplementation|testApi|compileOnly|runtimeOnly)\(\s*"([^"]+)"\s*\)`)
)

type libsCatalog struct {
	Versions  map[string]string            `toml:"versions"`
	Libraries map[string]map[string]any    `toml:"libraries"`
	Plugins   map[string]map[string]any    `toml:"plugins"`
}

// ImportGradle converts a Gradle Kotlin DSL project into smie.toml files.
func ImportGradle(dir string, overwrite bool) (int, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return 0, err
	}

	rootSmie := filepath.Join(absDir, "smie.toml")
	if !overwrite {
		if _, err := os.Stat(rootSmie); err == nil {
			return 0, fmt.Errorf("%s already exists (use --force to overwrite)", rootSmie)
		}
	}

	// Parse gradle/libs.versions.toml if present
	kotlinVer := config.DefaultKotlinVersion
	jvmVer := config.DefaultJVMTarget
	depsMap := make(map[string]string)
	bomsMap := make(map[string]string)

	libsPath := filepath.Join(absDir, "gradle", "libs.versions.toml")
	if _, err := os.Stat(libsPath); err == nil {
		var cat libsCatalog
		if _, err := toml.DecodeFile(libsPath, &cat); err == nil {
			if kv, ok := cat.Versions["kotlin"]; ok && kv != "" {
				kotlinVer = kv
			}
			if sbv, ok := cat.Versions["spring-boot"]; ok && sbv != "" {
				bomsMap["spring-boot"] = "org.springframework.boot:spring-boot-dependencies:" + sbv
			}
			for alias, entry := range cat.Libraries {
				mod, _ := entry["module"].(string)
				if mod == "" {
					g, _ := entry["group"].(string)
					n, _ := entry["name"].(string)
					if g != "" && n != "" {
						mod = g + ":" + n
					}
				}
				if mod == "" {
					continue
				}
				ver := ""
				if vStr, ok := entry["version"].(string); ok {
					ver = vStr
				} else if vMap, ok := entry["version"].(map[string]any); ok {
					if ref, ok := vMap["ref"].(string); ok {
						ver = cat.Versions[ref]
					}
				}
				if ver != "" {
					depsMap[alias] = mod + ":" + ver
				} else {
					depsMap[alias] = mod
				}
			}
		}
	}

	// Detect JVM version from root build.gradle.kts if present
	if rootGradle, err := os.ReadFile(filepath.Join(absDir, "build.gradle.kts")); err == nil {
		if m := reJavaLang.FindSubmatch(rootGradle); len(m) == 2 {
			jvmVer = string(m[1])
		}
	}

	// Parse settings.gradle.kts
	settingsPath := filepath.Join(absDir, "settings.gradle.kts")
	var modules []string
	if data, err := os.ReadFile(settingsPath); err == nil {
		text := string(data)
		for _, m := range reInclude.FindAllStringSubmatch(text, -1) {
			for _, q := range reQuoted.FindAllStringSubmatch(m[1], -1) {
				modID := strings.TrimPrefix(q[1], ":")
				modules = append(modules, modID)
			}
		}
	}
	sort.Strings(modules)

	wsName := filepath.Base(absDir)
	var sb strings.Builder
	sb.WriteString("[workspace]\n")
	sb.WriteString(fmt.Sprintf("name = %q\n", wsName))
	sb.WriteString(fmt.Sprintf("kotlin = %q\n", kotlinVer))
	sb.WriteString(fmt.Sprintf("jvm = %q\n", jvmVer))
	if len(modules) > 0 {
		sb.WriteString("modules = [\n")
		for _, m := range modules {
			sb.WriteString(fmt.Sprintf("  %q,\n", m))
		}
		sb.WriteString("]\n")
	}

	if len(bomsMap) > 0 {
		sb.WriteString("\n[boms]\n")
		keys := sortedKeys(bomsMap)
		for _, k := range keys {
			sb.WriteString(fmt.Sprintf("%q = %q\n", k, bomsMap[k]))
		}
	}

	if len(depsMap) > 0 {
		sb.WriteString("\n[dependencies]\n")
		keys := sortedKeys(depsMap)
		for _, k := range keys {
			sb.WriteString(fmt.Sprintf("%q = %q\n", k, depsMap[k]))
		}
	}

	if err := os.WriteFile(rootSmie, []byte(sb.String()), 0o644); err != nil {
		return 0, err
	}

	// Generate per-module smie.toml
	count := 1
	for _, modID := range modules {
		relDir := strings.ReplaceAll(modID, ":", string(filepath.Separator))
		modDir := filepath.Join(absDir, relDir)
		gradleFile := filepath.Join(modDir, "build.gradle.kts")
		if _, err := os.Stat(gradleFile); err != nil {
			continue
		}
		gBytes, err := os.ReadFile(gradleFile)
		if err != nil {
			continue
		}
		gText := string(gBytes)

		var deps, apiDeps, compileOnlyDeps, runtimeOnlyDeps, testDeps []string
		for _, m := range reProjDep.FindAllStringSubmatch(gText, -1) {
			kind := m[1]
			target := ":" + strings.TrimPrefix(m[2], ":")
			switch kind {
			case "api":
				apiDeps = append(apiDeps, target)
			case "testImplementation", "testApi":
				testDeps = append(testDeps, target)
			default:
				deps = append(deps, target)
			}
		}
		for _, m := range reLibDep.FindAllStringSubmatch(gText, -1) {
			kind := m[1]
			alias := strings.ReplaceAll(m[2], ".", "-")
			switch kind {
			case "api":
				apiDeps = append(apiDeps, alias)
			case "compileOnly":
				compileOnlyDeps = append(compileOnlyDeps, alias)
			case "runtimeOnly":
				runtimeOnlyDeps = append(runtimeOnlyDeps, alias)
			case "testImplementation", "testApi":
				testDeps = append(testDeps, alias)
			default:
				deps = append(deps, alias)
			}
		}
		for _, m := range reStrDep.FindAllStringSubmatch(gText, -1) {
			kind := m[1]
			coord := m[2]
			switch kind {
			case "api":
				apiDeps = append(apiDeps, coord)
			case "compileOnly":
				compileOnlyDeps = append(compileOnlyDeps, coord)
			case "runtimeOnly":
				runtimeOnlyDeps = append(runtimeOnlyDeps, coord)
			case "testImplementation", "testApi":
				testDeps = append(testDeps, coord)
			default:
				deps = append(deps, coord)
			}
		}

		var msb strings.Builder
		if len(deps) > 0 {
			writeTomlList(&msb, "deps", deps)
		}
		if len(apiDeps) > 0 {
			writeTomlList(&msb, "api_deps", apiDeps)
		}
		if len(compileOnlyDeps) > 0 {
			writeTomlList(&msb, "compile_only", compileOnlyDeps)
		}
		if len(runtimeOnlyDeps) > 0 {
			writeTomlList(&msb, "runtime_only", runtimeOnlyDeps)
		}
		if len(testDeps) > 0 {
			writeTomlList(&msb, "test_deps", testDeps)
		}
		if msb.Len() > 0 {
			if err := os.WriteFile(filepath.Join(modDir, "smie.toml"), []byte(msb.String()), 0o644); err != nil {
				return count, err
			}
			count++
		}
	}

	return count, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func writeTomlList(sb *strings.Builder, key string, items []string) {
	sb.WriteString(key + " = [\n")
	for _, it := range items {
		sb.WriteString(fmt.Sprintf("  %q,\n", it))
	}
	sb.WriteString("]\n")
}
