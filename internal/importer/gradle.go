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
	reInclude        = regexp.MustCompile(`include\(([^)]+)\)`)
	reRootProjName   = regexp.MustCompile(`(?m)^\s*rootProject\.name\s*=\s*"([^"]+)"`)
	reProjectDir     = regexp.MustCompile(`project\(\s*"([^"]+)"\s*\)\.projectDir\s*=\s*file\(\s*"([^"]+)"\s*\)`)
	reQuoted         = regexp.MustCompile(`"([^"]+)"`)
	reGroup          = regexp.MustCompile(`(?m)^\s*group\s*=\s*"([^"]+)"`)
	reVersion        = regexp.MustCompile(`(?m)^\s*version\s*=\s*"([^"]+)"`)
	reVersionProp    = regexp.MustCompile(`(?m)^\s*version\s*=\s*providers\.gradleProperty\("([^"]+)"\)`)
	reReleaseVersion = regexp.MustCompile(`(?m)^val releaseVersion\s*=.*orElse\("([^"]+)"\)`)
	reKotlinPlugVer  = regexp.MustCompile(`kotlin\("jvm"\)\s+version\s+"([^"]+)"`)
	reProjDep        = regexp.MustCompile(`(implementation|api|compileOnly|runtimeOnly|testImplementation|testApi|testRuntimeOnly)\(\s*project\(\s*"([^"]+)"\s*\)\s*\)`)
	reLibDep         = regexp.MustCompile(`"?(implementation|api|compileOnly|runtimeOnly|testImplementation|testApi|testRuntimeOnly|annotationProcessor|developmentOnly)"?\(\s*libs\.([a-zA-Z0-9_.]+)\s*\)`)
	reStrDep         = regexp.MustCompile(`"?(implementation|api|compileOnly|compileOnlyApi|runtimeOnly|testImplementation|testApi|testRuntimeOnly|annotationProcessor|developmentOnly)"?\(\s*"([^"]+)"\s*\)`)
	reAddDep         = regexp.MustCompile(`add\(\s*"(implementation|api|compileOnly|compileOnlyApi|runtimeOnly|testImplementation|testApi|testRuntimeOnly|annotationProcessor)"\s*,\s*"([^"]+)"\s*\)`)
	rePlatformDep    = regexp.MustCompile(`platform\(\s*"([^"]+)"\s*\)`)
	reGradPropExpr   = regexp.MustCompile(`\$\{providers\.gradleProperty\("([^"]+)"\)\.get\(\)\}`)
	reLocalValStr    = regexp.MustCompile(`(?m)^\s*val\s+([a-zA-Z0-9_]+)\s*=\s*"([^"]+)"`)
	reModuleDecl     = regexp.MustCompile(`(?m)^\s*(?:open\s+)?module\s+([a-zA-Z0-9_.]+)\s*\{`)
	reModuleReq      = regexp.MustCompile(`(?m)^\s*requires\s+(?:(transitive|static)\s+)*([a-zA-Z0-9_.]+)\s*;`)
	reExcludeGM      = regexp.MustCompile(`exclude\(\s*group\s*=\s*"([^"]+)"\s*,\s*module\s*=\s*"([^"]+)"\s*\)`)
	reExcludeG       = regexp.MustCompile(`exclude\(\s*group\s*=\s*"([^"]+)"\s*\)`)
	reLineComment    = regexp.MustCompile(`(?m)//.*$`)
)

type libsCatalog struct {
	Versions  map[string]string         `toml:"versions"`
	Libraries map[string]map[string]any `toml:"libraries"`
	Plugins   map[string]map[string]any `toml:"plugins"`
}

// ImportGradle converts a Gradle Kotlin DSL project (reai, eteo, or libraries) into smie.toml files.
// It also returns what it found but could not convert.
func ImportGradle(dir string, overwrite bool) (int, []string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return 0, nil, err
	}

	rootSmie := filepath.Join(absDir, "smie.toml")
	if !overwrite {
		if _, err := os.Stat(rootSmie); err == nil {
			return 0, nil, fmt.Errorf("%s already exists (use --force to overwrite)", rootSmie)
		}
	}

	settingsBytes, _ := os.ReadFile(filepath.Join(absDir, "settings.gradle.kts"))
	settingsText := string(settingsBytes)
	rootBuildBytes, _ := os.ReadFile(filepath.Join(absDir, "build.gradle.kts"))
	rootBuildText := string(rootBuildBytes)
	rootProps := readProps(filepath.Join(absDir, "gradle.properties"))

	isReaiConventions := strings.Contains(settingsText, `id("no.reai.settings")`)
	isEteoConventions := fileExists(filepath.Join(absDir, "build-logic", "src", "main", "kotlin", "eteo.jvm-conventions.gradle.kts"))

	// Parse gradle/libs.versions.toml
	kotlinVer := config.DefaultKotlinVersion
	kspVer := config.DefaultKSPVersion
	if v := rootProps["kotlinVersion"]; v != "" {
		kotlinVer = v
	}
	if v := rootProps["kspVersion"]; v != "" {
		kspVer = v
	}
	springBootVer := ""
	vevVer := ""
	thimVer := ""
	rissVer := ""
	pgwayVer := ""
	depsMap := make(map[string]string)
	bomsMap := make(map[string]string)

	libsPath := filepath.Join(absDir, "gradle", "libs.versions.toml")
	if !fileExists(libsPath) {
		if parentLibs := filepath.Join(filepath.Dir(absDir), "gradle", "libs.versions.toml"); fileExists(parentLibs) {
			libsPath = parentLibs
		}
	}
	if fileExists(libsPath) {
		var cat libsCatalog
		if _, err := toml.DecodeFile(libsPath, &cat); err == nil {
			if v := cat.Versions["kotlin"]; v != "" {
				kotlinVer = v
			}
			if v := cat.Versions["spring-boot"]; v != "" {
				springBootVer = v
			}
			if v := cat.Versions["vev"]; v != "" {
				vevVer = v
			}
			if v := cat.Versions["thim"]; v != "" {
				thimVer = v
			}
			if v := cat.Versions["riss"]; v != "" {
				rissVer = v
			}
			if v := cat.Versions["pgway"]; v != "" {
				pgwayVer = v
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

	if fileExists(libsPath) {
		var cat libsCatalog
		if _, err := toml.DecodeFile(libsPath, &cat); err == nil {
			for name, v := range cat.Versions {
				rootProps["libs.versions."+strings.ReplaceAll(name, "-", ".")+".get()"] = v
			}
		}
	}
	if m := reKotlinPlugVer.FindStringSubmatch(rootBuildText); len(m) == 2 {
		kotlinVer = m[1]
	}

	// Detect workspace group & version
	wsName := filepath.Base(absDir)
	if m := reRootProjName.FindStringSubmatch(settingsText); len(m) == 2 {
		wsName = m[1]
	}
	isUtin := wsName == "utin"
	wsGroup := wsName
	wsVersion := "0.0.1-SNAPSHOT"
	if isReaiConventions {
		if isUtin {
			wsGroup = "no.utin"
		} else {
			wsGroup = "no.reai"
		}
	}
	if m := reGroup.FindStringSubmatch(rootBuildText); len(m) == 2 {
		wsGroup = m[1]
	}
	if m := reVersion.FindStringSubmatch(rootBuildText); len(m) == 2 {
		wsVersion = m[1]
	} else if m := reVersion.FindStringSubmatch(settingsText); len(m) == 2 {
		wsVersion = m[1]
	} else if m := reVersionProp.FindStringSubmatch(rootBuildText); len(m) == 2 && rootProps[m[1]] != "" {
		wsVersion = rootProps[m[1]]
	} else if m := reReleaseVersion.FindStringSubmatch(rootBuildText); len(m) == 2 {
		wsVersion = m[1]
	}
	if wsGroup == wsName {
		if m := reGroup.FindStringSubmatch(settingsText); len(m) == 2 {
			wsGroup = m[1]
		}
	}

	// Parse modules and custom projectDir mappings from settings.gradle.kts
	skipped := unsupported("build.gradle.kts", rootBuildText)
	var modules []string
	seenMod := make(map[string]bool)
	moduleDirs := make(map[string]string)
	cleanSettings := expandLoops(reLineComment.ReplaceAllString(settingsText, ""))
	for _, m := range reProjectDir.FindAllStringSubmatch(cleanSettings, -1) {
		modID := strings.TrimPrefix(m[1], ":")
		moduleDirs[modID] = m[2]
	}
	for _, m := range reInclude.FindAllStringSubmatch(cleanSettings, -1) {
		for _, q := range reQuoted.FindAllStringSubmatch(m[1], -1) {
			modID := strings.TrimPrefix(q[1], ":")
			if strings.Contains(modID, "$") {
				skipped = append(skipped, "settings.gradle.kts: modules with computed names: "+modID)
				continue
			}
			if !seenMod[modID] {
				seenMod[modID] = true
				modules = append(modules, modID)
			}
		}
	}
	sort.Strings(modules)

	// Scan root build.gradle.kts and module build files for BOMs and subprojects defaults
	var subCompileOnly, subTestDeps, subTestRuntimeOnly []string
	for _, pm := range rePlatformDep.FindAllStringSubmatch(rootBuildText, -1) {
		coord := pm[1]
		if strings.Contains(coord, "$") {
			continue
		}
		parts := strings.Split(coord, ":")
		if len(parts) == 3 {
			bomsMap[parts[1]] = coord
		}
	}
	if subBlock := extractBlock(reLineComment.ReplaceAllString(rootBuildText, ""), "subprojects"); subBlock != "" {
		for _, m := range reAddDep.FindAllStringSubmatch(subBlock, -1) {
			switch m[1] {
			case "compileOnly", "compileOnlyApi":
				subCompileOnly = appendUnique(subCompileOnly, m[2])
			case "testImplementation", "testApi":
				subTestDeps = appendUnique(subTestDeps, m[2])
			case "testRuntimeOnly":
				subTestRuntimeOnly = appendUnique(subTestRuntimeOnly, m[2])
			}
		}
	}

	// Map JPMS module names (from module-info.java) to Smie module IDs
	jpmsModToID := make(map[string]string)
	for _, modID := range modules {
		relDir := strings.ReplaceAll(modID, ":", string(filepath.Separator))
		if custom, ok := moduleDirs[modID]; ok {
			relDir = filepath.FromSlash(custom)
		}
		if mi, err := os.ReadFile(filepath.Join(absDir, relDir, "src", "main", "java", "module-info.java")); err == nil {
			if m := reModuleDecl.FindSubmatch(mi); len(m) == 2 {
				jpmsModToID[string(m[1])] = modID
			}
		}
		if b, err := os.ReadFile(filepath.Join(absDir, relDir, "build.gradle.kts")); err == nil {
			for _, pm := range rePlatformDep.FindAllStringSubmatch(string(b), -1) {
				coord := pm[1]
				if strings.Contains(coord, "$") {
					continue
				}
				parts := strings.Split(coord, ":")
				if len(parts) == 3 {
					bomsMap[parts[1]] = coord
				}
			}
		}
	}

	// Write root smie.toml
	var sb strings.Builder
	sb.WriteString("[workspace]\n")
	sb.WriteString(fmt.Sprintf("name = %q\n", wsName))
	sb.WriteString(fmt.Sprintf("group = %q\n", wsGroup))
	sb.WriteString(fmt.Sprintf("version = %q\n", wsVersion))
	sb.WriteString(fmt.Sprintf("kotlin = %q\n", kotlinVer))
	if kspVer != "" && (thimVer != "" || rissVer != "") {
		sb.WriteString(fmt.Sprintf("ksp = %q\n", kspVer))
	}
	if springBootVer != "" {
		sb.WriteString(fmt.Sprintf("spring_boot = %q\n", springBootVer))
	}
	if vevVer != "" {
		sb.WriteString(fmt.Sprintf("vev = %q\n", vevVer))
	}
	if thimVer != "" {
		sb.WriteString(fmt.Sprintf("thim = %q\n", thimVer))
	}
	if rissVer != "" {
		sb.WriteString(fmt.Sprintf("riss = %q\n", rissVer))
	}
	if pgwayVer != "" {
		sb.WriteString(fmt.Sprintf("pgway = %q\n", pgwayVer))
	}
	if len(modules) > 0 {
		sb.WriteString("modules = [\n")
		for _, m := range modules {
			sb.WriteString(fmt.Sprintf("  %q,\n", m))
		}
		sb.WriteString("]\n")
	}
	if len(moduleDirs) > 0 {
		sb.WriteString("\n[workspace.module_dirs]\n")
		for _, k := range sortedKeys(moduleDirs) {
			sb.WriteString(fmt.Sprintf("%q = %q\n", k, moduleDirs[k]))
		}
	}

	// Defaults section for reai / eteo conventions
	if isReaiConventions {
		sb.WriteString("\n[defaults]\n")
		sb.WriteString("plugins = [\"spring\"]\n")
		sb.WriteString("deps = [\"kotlin-reflect\", \"jackson-module-kotlin\", \"riss-runtime\", \"spring-boot-starter-jdbc\"]\n")
		sb.WriteString("kotlin_args = [\n")
		sb.WriteString("  \"-Werror\",\n")
		sb.WriteString("  \"-java-parameters\",\n")
		sb.WriteString("  \"-Xemit-jvm-type-annotations\",\n")
		sb.WriteString("  \"-Xno-source-debug-extension\",\n")
		sb.WriteString("  \"-Wextra\",\n")
		sb.WriteString("  \"-Xwarning-level=REDUNDANT_VISIBILITY_MODIFIER:disabled\",\n")
		sb.WriteString("  \"-Xjspecify-annotations=strict\",\n")
		sb.WriteString("  \"-Xconsistent-data-class-copy-visibility\",\n")
		sb.WriteString("  \"-Xreturn-value-checker=full\",\n")
		sb.WriteString("]\n")
		sb.WriteString("javac_args = [\"--enable-preview\", \"-parameters\", \"-Xlint:all\", \"-Werror\"]\n")
		sb.WriteString("vev_migrations = \"db/src/main/resources/db/migration\"\n")
		if packages := extractStringListSet(rootBuildText, "packagePrefixes"); len(packages) > 0 {
			writeTomlList(&sb, "vev_call_graph_packages", packages)
		}
		if binders := extractStringListSet(rootBuildText, "tenantBinders"); len(binders) > 0 {
			writeTomlList(&sb, "vev_tenant_binders", binders)
		}
	} else if isEteoConventions {
		sb.WriteString("\n[defaults]\n")
		sb.WriteString("kotlin_args = [\n")
		sb.WriteString("  \"-Werror\",\n")
		sb.WriteString("  \"-Wextra\",\n")
		sb.WriteString("  \"-Xreturn-value-checker=full\",\n")
		sb.WriteString("  \"-Xjspecify-annotations=strict\",\n")
		sb.WriteString("  \"-Xconsistent-data-class-copy-visibility\",\n")
		sb.WriteString("]\n")
		sb.WriteString("javac_args = [\"-Xlint:all\", \"-Werror\"]\n")
		sb.WriteString("vev_migrations = \"web-app/src/main/resources/db/migration\"\n")
		sb.WriteString("vev_package_prefix = \"no.eteo.sql.\"\n")
	} else if len(subCompileOnly) > 0 || len(subTestDeps) > 0 || len(subTestRuntimeOnly) > 0 || strings.Contains(rootBuildText, "workingDir = rootProject.projectDir") {
		sb.WriteString("\n[defaults]\n")
		if len(subCompileOnly) > 0 {
			writeTomlList(&sb, "compile_only", subCompileOnly)
		}
		if len(subTestDeps) > 0 {
			writeTomlList(&sb, "test_deps", subTestDeps)
		}
		if len(subTestRuntimeOnly) > 0 {
			writeTomlList(&sb, "test_runtime_only", subTestRuntimeOnly)
		}
		if strings.Contains(rootBuildText, "workingDir = rootProject.projectDir") {
			sb.WriteString("test_working_dir = \"root\"\n")
		}
	}

	if len(bomsMap) > 0 {
		sb.WriteString("\n[boms]\n")
		for _, k := range sortedKeys(bomsMap) {
			sb.WriteString(fmt.Sprintf("%q = %q\n", k, bomsMap[k]))
		}
	}

	if len(depsMap) > 0 {
		sb.WriteString("\n[dependencies]\n")
		for _, k := range sortedKeys(depsMap) {
			sb.WriteString(fmt.Sprintf("%q = %q\n", k, depsMap[k]))
		}
	}

	// Workspace-level checks (e.g. eteo image-resource-check, reai build conventions)
	if strings.Contains(rootBuildText, `id("image-resource-check")`) {
		sb.WriteString("\n[[checks]]\n")
		sb.WriteString("name = \"image-resources\"\n")
		sb.WriteString("kind = \"image-resources\"\n")
		sb.WriteString("[checks.config]\n")
		sb.WriteString("static_root = \"web-app/src/main/resources/static\"\n")
		sb.WriteString("quiz_data_root = \"quiz/src/main/resources/quiz_data\"\n")
	}
	if isReaiConventions {
		sb.WriteString("\n[[checks]]\n")
		sb.WriteString("name = \"build-conventions\"\n")
		sb.WriteString("kind = \"conventions\"\n")
		sb.WriteString("[checks.config]\n")
		if isUtin {
			sb.WriteString("require_controller_authorization = \"false\"\n")
		} else {
			sb.WriteString("require_controller_authorization = \"true\"\n")
		}
		sb.WriteString("\n[[checks]]\n")
		sb.WriteString("name = \"module-dependencies\"\n")
		sb.WriteString("kind = \"module-deps\"\n")
		if webGradle, err := os.ReadFile(filepath.Join(absDir, "web-app", "build.gradle.kts")); err == nil {
			if strings.Contains(string(webGradle), "VerifyAgentsApiLinks") {
				sb.WriteString("\n[[checks]]\n")
				sb.WriteString("name = \"agents-api-links\"\n")
				sb.WriteString("kind = \"agents-api-links\"\n")
			}
		}
	}

	if err := os.WriteFile(rootSmie, []byte(sb.String()), 0o644); err != nil {
		return 0, nil, err
	}

	// Generate per-module smie.toml
	count := 1
	for _, modID := range modules {
		relDir := strings.ReplaceAll(modID, ":", string(filepath.Separator))
		if custom, ok := moduleDirs[modID]; ok {
			relDir = filepath.FromSlash(custom)
		}
		modDir := filepath.Join(absDir, relDir)
		if err := writeModuleToml(absDir, modID, modDir, isReaiConventions, isEteoConventions, rootProps, jpmsModToID, kotlinVer); err != nil {
			return count, nil, err
		}
		if fileExists(filepath.Join(modDir, "smie.toml")) {
			count++
		}
		if b, err := os.ReadFile(filepath.Join(modDir, "build.gradle.kts")); err == nil {
			props := map[string]string{}
			for k, v := range rootProps {
				props[k] = v
			}
			for _, vm := range reLocalValStr.FindAllStringSubmatch(string(b), -1) {
				props[vm[1]] = vm[2]
			}
			text := expandLoops(expandKotlinDeps(expandGradleProps(string(b), props), kotlinVer))
			skipped = append(skipped, unsupported(filepath.ToSlash(filepath.Join(relDir, "build.gradle.kts")), text)...)
		}
	}

	return count, skipped, nil
}

func writeModuleToml(rootDir, modID, modDir string, isReai, isEteo bool, rootProps map[string]string, jpmsModToID map[string]string, kotlinVer string) error {
	gradleFile := filepath.Join(modDir, "build.gradle.kts")
	gBytes, _ := os.ReadFile(gradleFile)
	mergedProps := make(map[string]string, len(rootProps))
	for k, v := range rootProps {
		mergedProps[k] = v
	}
	for _, vm := range reLocalValStr.FindAllStringSubmatch(string(gBytes), -1) {
		mergedProps[vm[1]] = vm[2]
	}
	rawText := expandLoops(expandKotlinDeps(expandGradleProps(string(gBytes), mergedProps), kotlinVer))
	cleanText := stripConstraintsBlock(reLineComment.ReplaceAllString(rawText, ""))

	// Check module gradle.properties for reai.kotlinOnly=true
	kotlinOnly := false
	if propBytes, err := os.ReadFile(filepath.Join(modDir, "gradle.properties")); err == nil {
		if strings.Contains(string(propBytes), "reai.kotlinOnly=true") {
			kotlinOnly = true
		}
	}

	hasSpringBoot := strings.Contains(cleanText, `id("org.springframework.boot")`) || strings.Contains(cleanText, `libs.plugins.spring.boot`)
	hasSpringPlugin := strings.Contains(cleanText, `libs.plugins.kotlin.plugin.spring`) || strings.Contains(cleanText, `org.jetbrains.kotlin.plugin.spring`)
	hasVev := strings.Contains(cleanText, `libs.plugins.vev`) || strings.Contains(cleanText, `id("no.beint.vev")`) || strings.Contains(cleanText, `id("eteo.vev-conventions")`)
	hasEteoVev := strings.Contains(cleanText, `id("eteo.vev-conventions")`)
	hasThim := strings.Contains(cleanText, `id("no.beint.thim")`) || strings.Contains(cleanText, `libs.plugins.thim`)
	hasRiss := strings.Contains(cleanText, `alias(libs.plugins.riss)`) || strings.Contains(cleanText, `id("no.beint.riss")`)
	hasRissVal := strings.Contains(cleanText, `libs.plugins.riss.validation`) || strings.Contains(cleanText, `id("no.beint.riss.validation")`)
	hasPgway := strings.Contains(cleanText, `libs.plugins.pgway`) || strings.Contains(cleanText, `id("no.beint.pgway")`)
	hasQuizData := strings.Contains(cleanText, `id("quiz-data-compilation")`)
	hasGraphql := strings.Contains(cleanText, `GenerateGraphqlTask`)
	hasMcpCatalog := strings.Contains(cleanText, `compileMcpCatalog`)

	// Parse dependencies
	var devDeps []string
	var deps, apiDeps, compileOnlyDeps, runtimeOnlyDeps, testDeps, testRuntimeOnlyDeps, apDeps []string
	if hasEteoVev && modID != "db" {
		deps = appendUnique(deps, ":db")
	}

	addDep := func(kind, val string) {
		switch kind {
		case "api":
			apiDeps = appendUnique(apiDeps, val)
		case "compileOnly", "compileOnlyApi":
			compileOnlyDeps = appendUnique(compileOnlyDeps, val)
		case "runtimeOnly":
			runtimeOnlyDeps = appendUnique(runtimeOnlyDeps, val)
		case "testImplementation", "testApi":
			testDeps = appendUnique(testDeps, val)
		case "testRuntimeOnly":
			testRuntimeOnlyDeps = appendUnique(testRuntimeOnlyDeps, val)
		case "annotationProcessor":
			apDeps = appendUnique(apDeps, val)
		case "developmentOnly":
			devDeps = appendUnique(devDeps, val)
		default:
			deps = appendUnique(deps, val)
		}
	}

	// Auto-wire JPMS module-info.java internal workspace requires
	if mi, err := os.ReadFile(filepath.Join(modDir, "src", "main", "java", "module-info.java")); err == nil {
		for _, m := range reModuleReq.FindAllStringSubmatch(string(mi), -1) {
			reqMod := m[2]
			if targetID, ok := jpmsModToID[reqMod]; ok && targetID != modID {
				if strings.Contains(m[0], "transitive") {
					addDep("api", ":"+targetID)
				} else {
					addDep("implementation", ":"+targetID)
				}
			}
		}
	}

	for _, m := range reProjDep.FindAllStringSubmatch(cleanText, -1) {
		target := ":" + strings.TrimPrefix(m[2], ":")
		addDep(m[1], target)
	}
	for _, m := range reLibDep.FindAllStringSubmatch(cleanText, -1) {
		alias := strings.ReplaceAll(m[2], ".", "-")
		addDep(m[1], alias)
	}
	for _, m := range reStrDep.FindAllStringSubmatch(cleanText, -1) {
		if strings.Contains(m[2], "$") {
			continue
		}
		addDep(m[1], m[2])
	}

	// Runtime excludes
	var runtimeExcludes []string
	for _, m := range reExcludeGM.FindAllStringSubmatch(cleanText, -1) {
		runtimeExcludes = appendUnique(runtimeExcludes, m[1]+":"+m[2])
	}
	for _, m := range reExcludeG.FindAllStringSubmatch(cleanText, -1) {
		runtimeExcludes = appendUnique(runtimeExcludes, m[1])
	}

	var msb strings.Builder
	if kotlinOnly {
		msb.WriteString("kotlin_only = true\n")
	}
	if hasSpringBoot {
		msb.WriteString("type = \"spring-boot\"\n")
		if mainCls := detectSpringBootMain(modDir); mainCls != "" {
			msb.WriteString(fmt.Sprintf("main = %q\n", mainCls))
		}
	}
	if hasSpringPlugin && !isReai {
		msb.WriteString("plugins = [\"spring\"]\n")
	}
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
	if len(testRuntimeOnlyDeps) > 0 {
		writeTomlList(&msb, "test_runtime_only", testRuntimeOnlyDeps)
	}
	if len(apDeps) > 0 {
		writeTomlList(&msb, "annotation_processors", apDeps)
	}
	if hasQuizData {
		writeTomlList(&msb, "resource_excludes", []string{"quiz_data/*.yaml"})
	}

	// [spring_boot]
	if hasSpringBoot {
		msb.WriteString("\n[spring_boot]\n")
		msb.WriteString("enabled = true\n")
		if len(runtimeExcludes) > 0 {
			writeTomlList(&msb, "runtime_excludes", runtimeExcludes)
		}
	}

	writeDevTable(&msb, cleanText, devDeps)

	// [vev]
	hasVevChecks := strings.Contains(cleanText, "verifyVevTableUsage") || strings.Contains(cleanText, "verifyVevCallGraph")
	if hasVev || hasVevChecks {
		msb.WriteString("\n[vev]\n")
		if hasVev {
			msb.WriteString("enabled = true\n")
		} else {
			msb.WriteString("enabled = false\n")
		}
		vevBlock := extractBlock(cleanText, "generateVev")
		if vevBlock == "" {
			vevBlock = extractNamedTaskBlock(cleanText, "generateVev")
		}
		if vevBlock != "" {
			if pkg := extractQuotedSet(vevBlock, "packageName"); pkg != "" {
				msb.WriteString(fmt.Sprintf("package = %q\n", pkg))
			}
			if cls := extractQuotedSet(vevBlock, "className"); cls != "" {
				msb.WriteString(fmt.Sprintf("class_name = %q\n", cls))
			}
			if mig := extractDirSet(vevBlock, "migrations"); mig != "" {
				msb.WriteString(fmt.Sprintf("migrations = %q\n", mig))
			}
		}
		if strings.Contains(cleanText, "verifyVevTableUsage") {
			msb.WriteString("verify_table_usage = true\n")
			if tb := extractNamedTaskBlock(cleanText, "verifyVevTableUsage"); tb != "" {
				if ignored := extractStringListSet(tb, "ignoredTables"); len(ignored) > 0 {
					writeTomlList(&msb, "ignored_tables", ignored)
				}
				if schemas := extractStringListSet(tb, "schemas"); len(schemas) > 0 {
					writeTomlList(&msb, "schemas", schemas)
				}
			}
		}
		if strings.Contains(cleanText, "verifyVevCallGraph") {
			msb.WriteString("verify_call_graph = true\n")
			block := extractNamedTaskBlock(cleanText, "verifyVevCallGraph")
			if packages := extractStringListSet(block, "packagePrefixes"); len(packages) > 0 {
				writeTomlList(&msb, "call_graph_packages", packages)
			}
			if binders := extractStringListSet(block, "tenantBinders"); len(binders) > 0 {
				writeTomlList(&msb, "tenant_binders", binders)
			}
		}
	}

	// [thim]
	if hasThim {
		msb.WriteString("\n[thim]\n")
		msb.WriteString("enabled = true\n")
		if tb := extractBlock(cleanText, "thim"); tb != "" {
			if v := extractDirSet(tb, "templates"); v != "" {
				msb.WriteString(fmt.Sprintf("templates = %q\n", v))
			}
			if v := extractDirSet(tb, "messages"); v != "" {
				msb.WriteString(fmt.Sprintf("messages = %q\n", v))
			}
			if v := extractQuotedSet(tb, "defaultLocale"); v != "" {
				msb.WriteString(fmt.Sprintf("default_locale = %q\n", v))
			}
			if list := extractStringListSet(tb, "supportedLocales"); len(list) > 0 {
				writeTomlList(&msb, "supported_locales", list)
			}
			if v := extractQuotedSet(tb, "generatedPackage"); v != "" {
				msb.WriteString(fmt.Sprintf("generated_package = %q\n", v))
			}
			if v := extractQuotedSet(tb, "registryName"); v != "" {
				msb.WriteString(fmt.Sprintf("registry_name = %q\n", v))
			}
			if v := extractQuotedSet(tb, "messagesName"); v != "" {
				msb.WriteString(fmt.Sprintf("messages_name = %q\n", v))
			}
			if v := extractQuotedSet(tb, "routesName"); v != "" {
				msb.WriteString(fmt.Sprintf("routes_name = %q\n", v))
			}
			if b, ok := extractBoolSet(tb, "generateRoutes"); ok {
				msb.WriteString(fmt.Sprintf("generate_routes = %v\n", b))
			}
			if list := extractStringListSet(tb, "modelPackages"); len(list) > 0 {
				writeTomlList(&msb, "model_packages", list)
			}
			if list := extractStringListSet(tb, "trustedPaths"); len(list) > 0 {
				writeTomlList(&msb, "trusted_paths", list)
			}
			if b, ok := extractBoolSet(tb, "validateRoutes"); ok {
				msb.WriteString(fmt.Sprintf("validate_routes = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "generateMessages"); ok {
				msb.WriteString(fmt.Sprintf("generate_messages = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "strictTemplates"); ok {
				msb.WriteString(fmt.Sprintf("strict_templates = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "failOnUnusedMessages"); ok {
				msb.WriteString(fmt.Sprintf("fail_on_unused_messages = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "failOnUnusedFragments"); ok {
				msb.WriteString(fmt.Sprintf("fail_on_unused_fragments = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "strictModels"); ok {
				msb.WriteString(fmt.Sprintf("strict_models = %v\n", b))
			}
			if v := extractDirSet(tb, "css"); v != "" {
				msb.WriteString(fmt.Sprintf("css = %q\n", v))
			}
			if extCSS := extractExternalCSS(tb); len(extCSS) > 0 {
				writeTomlList(&msb, "external_css", extCSS)
			}
			if list := extractStringListSet(tb, "runtimeCssClasses"); len(list) > 0 {
				if strings.Contains(tb, "runtimeCssClasses.addAll") {
					list = mergeUnique([]string{"htmx-request", "htmx-indicator"}, list)
				}
				writeTomlList(&msb, "runtime_css_classes", list)
			} else {
				writeTomlList(&msb, "runtime_css_classes", []string{"htmx-request", "htmx-indicator"})
			}
			if list := extractStringListSet(tb, "runtimeIds"); len(list) > 0 {
				writeTomlList(&msb, "runtime_ids", list)
			}
			if list := extractStringListSet(tb, "ignoredCssVariablePrefixes"); len(list) > 0 {
				writeTomlList(&msb, "ignored_css_variable_prefixes", list)
			}
			if list := extractStringListSet(tb, "checkedCssClassPrefixes"); len(list) > 0 {
				writeTomlList(&msb, "checked_css_class_prefixes", list)
			}
			if b, ok := extractBoolSet(tb, "failOnUnusedCss"); ok {
				msb.WriteString(fmt.Sprintf("fail_on_unused_css = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "failOnUnusedCssVariables"); ok {
				msb.WriteString(fmt.Sprintf("fail_on_unused_css_variables = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "failOnUnstyledCss"); ok {
				msb.WriteString(fmt.Sprintf("fail_on_unstyled_css = %v\n", b))
			}
			if b, ok := extractBoolSet(tb, "failOnBrokenIdReferences"); ok {
				msb.WriteString(fmt.Sprintf("fail_on_broken_id_references = %v\n", b))
			}
		} else {
			writeTomlList(&msb, "runtime_css_classes", []string{"htmx-request", "htmx-indicator"})
		}
	}

	// [riss]
	if hasRiss || hasRissVal {
		msb.WriteString("\n[riss]\n")
		msb.WriteString("enabled = true\n")
		if hasRissVal && !hasRiss {
			msb.WriteString("catalog = false\n")
			if rb := extractBlock(cleanText, "rissValidation"); rb != "" {
				if b, ok := extractBoolSet(rb, "requireValidRequestBody"); ok {
					msb.WriteString(fmt.Sprintf("lint_require_valid_request_body = %v\n", b))
				}
			}
		} else {
			msb.WriteString("catalog = true\n")
			if rb := extractBlock(cleanText, "riss"); rb != "" {
				if v := extractQuotedSet(rb, "generatedPackage"); v != "" {
					msb.WriteString(fmt.Sprintf("generated_package = %q\n", v))
				}
				if v := extractQuotedSet(rb, "registryName"); v != "" {
					msb.WriteString(fmt.Sprintf("registry_name = %q\n", v))
				}
				if v := extractQuotedSet(rb, "specName"); v != "" {
					msb.WriteString(fmt.Sprintf("spec_name = %q\n", v))
				}
				if v := extractQuotedSet(rb, "title"); v != "" {
					msb.WriteString(fmt.Sprintf("title = %q\n", v))
				}
				if v := extractQuotedSet(rb, "version"); v != "" {
					msb.WriteString(fmt.Sprintf("version = %q\n", v))
				}
				if v := extractQuotedSet(rb, "lintEnumPattern"); v != "" {
					msb.WriteString(fmt.Sprintf("lint_enum_pattern = %q\n", v))
				}
				if v := extractQuotedSet(rb, "lintPageSchemaPrefix"); v != "" {
					msb.WriteString(fmt.Sprintf("lint_page_schema_prefix = %q\n", v))
				}
				if list := extractStringListSet(rb, "scanPackages"); len(list) > 0 {
					writeTomlList(&msb, "scan_packages", list)
				}
				if list := extractStringListSet(rb, "paths"); len(list) > 0 {
					writeTomlList(&msb, "paths", list)
				}
				if list := extractStringListSet(rb, "excludePaths"); len(list) > 0 {
					writeTomlList(&msb, "exclude_paths", list)
				}
				if list := extractStringListSet(rb, "lintBannedSchemaSuffixes"); len(list) > 0 {
					writeTomlList(&msb, "lint_banned_schema_suffixes", list)
				}
				if list := extractStringListSet(rb, "lintPublicPaths"); len(list) > 0 {
					writeTomlList(&msb, "lint_public_paths", list)
				}
				if b, ok := extractBoolSet(rb, "lintPositiveIds"); ok {
					msb.WriteString(fmt.Sprintf("lint_positive_ids = %v\n", b))
				}
				if b, ok := extractBoolSet(rb, "lintKebabPaths"); ok {
					msb.WriteString(fmt.Sprintf("lint_kebab_paths = %v\n", b))
				}
				if b, ok := extractBoolSet(rb, "lintRequireSummary"); ok {
					msb.WriteString(fmt.Sprintf("lint_require_summary = %v\n", b))
				}
				if b, ok := extractBoolSet(rb, "lintRequireValidRequestBody"); ok {
					msb.WriteString(fmt.Sprintf("lint_require_valid_request_body = %v\n", b))
				}
				if b, ok := extractBoolSet(rb, "lintRequireAuthorization"); ok {
					msb.WriteString(fmt.Sprintf("lint_require_authorization = %v\n", b))
				}
				if b, ok := extractBoolSet(rb, "strict"); ok {
					msb.WriteString(fmt.Sprintf("strict = %v\n", b))
				}
				if strings.Contains(rb, "api-retired-names.properties") {
					msb.WriteString("lint_banned_names_file = \"src/main/resources/api-retired-names.properties\"\n")
				}
				if m := extractMapOf(rb, "lintBannedNamePatterns"); len(m) > 0 {
					writeTomlMap(&msb, "lint_banned_name_patterns", m)
				}
				if m := extractMapOf(rb, "lintFormatBySuffix"); len(m) > 0 {
					writeTomlMap(&msb, "lint_format_by_suffix", m)
				}
			}
		}
	}

	// [pgway]
	if hasPgway {
		msb.WriteString("\n[pgway]\n")
		msb.WriteString("enabled = true\n")
		if pb := extractBlock(cleanText, "pgway"); pb != "" {
			if v := extractQuotedSet(pb, "schema"); v != "" {
				msb.WriteString(fmt.Sprintf("schema = %q\n", v))
			}
			if v := extractQuotedSet(pb, "tenantColumn"); v != "" {
				msb.WriteString(fmt.Sprintf("tenant_column = %q\n", v))
			}
			if list := extractStringListSet(pb, "allowedCrossTenantForeignKeys"); len(list) > 0 {
				writeTomlList(&msb, "allowed_cross_tenant_fks", list)
			}
			if b, ok := extractBoolSet(pb, "lintRedundantIndexes"); ok {
				msb.WriteString(fmt.Sprintf("lint_redundant_indexes = %v\n", b))
			}
			if b, ok := extractBoolSet(pb, "lintUnreferencedCompositeUnique"); ok {
				msb.WriteString(fmt.Sprintf("lint_unreferenced_composite_unique = %v\n", b))
			}
			if b, ok := extractBoolSet(pb, "forbidExplicitNames"); ok {
				msb.WriteString(fmt.Sprintf("forbid_explicit_names = %v\n", b))
			}
		}
	}

	// [[generators]]
	if hasQuizData {
		msb.WriteString("\n[[generators]]\n")
		msb.WriteString("name = \"quiz-data\"\n")
		msb.WriteString("kind = \"quiz-data\"\n")
		msb.WriteString("inputs = [\"src/main/resources/quiz_data\"]\n")
		msb.WriteString("output_kind = \"resources\"\n")
		msb.WriteString("resources_prefix = \"quiz_data\"\n")
	}
	if hasGraphql {
		pkg := ""
		if gBlock := extractNamedTaskBlock(cleanText, "generateGraphql"); gBlock != "" {
			pkg = extractQuotedSet(gBlock, "packageName")
		}
		if pkg == "" {
			pkg = extractQuotedSet(cleanText, "packageName")
		}
		msb.WriteString("\n[[generators]]\n")
		msb.WriteString("name = \"graphql\"\n")
		msb.WriteString("kind = \"graphql\"\n")
		msb.WriteString("schema = \"src/main/graphql/schema.json\"\n")
		msb.WriteString("inputs = [\"src/main/graphql\"]\n")
		msb.WriteString("output_kind = \"kotlin\"\n")
		msb.WriteString(fmt.Sprintf("package = %q\n", pkg))
	}
	if hasMcpCatalog {
		specMod := "public-api"
		specRel := "no/reai/public_api/riss/generated/RissSpec.agents.json"
		outName := "reai-mcp.json"
		if reSpec := regexp.MustCompile(`"([^"]+)/build/riss/spec/([^"]+\.agents\.json)"`); true {
			if m := reSpec.FindStringSubmatch(cleanText); len(m) == 3 {
				specMod = strings.TrimPrefix(m[1], ":")
				specRel = m[2]
			}
		}
		if reOut := regexp.MustCompile(`generated/mcp/([^"]+\.json)`); true {
			if m := reOut.FindStringSubmatch(cleanText); len(m) == 2 {
				outName = m[1]
			}
		}
		specPath := fmt.Sprintf("$ROOT/.smie/riss-spec/%s/%s", specMod, specRel)
		msb.WriteString("\n[[generators]]\n")
		msb.WriteString("name = \"mcp-catalog\"\n")
		msb.WriteString("kind = \"java-exec\"\n")
		msb.WriteString("output_kind = \"resources\"\n")
		msb.WriteString("main_class = \"no.beint.riss.mcp.Main\"\n")
		msb.WriteString("classpath_deps = [\"riss-mcp\"]\n")
		msb.WriteString(fmt.Sprintf("depends_on_modules = [%q]\n", specMod))
		msb.WriteString(fmt.Sprintf("inputs = [%q]\n", specPath))
		msb.WriteString(fmt.Sprintf("args = [\"compile\", \"--spec\", %q, \"--out\", %q]\n", specPath, "$OUT/mcp/"+outName))
	}

	if msb.Len() > 0 {
		return os.WriteFile(filepath.Join(modDir, "smie.toml"), []byte(msb.String()), 0o644)
	}
	return nil
}

func detectSpringBootMain(modDir string) string {
	var found string
	_ = filepath.WalkDir(filepath.Join(modDir, "src", "main"), func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() || found != "" {
			return err
		}
		if !strings.HasSuffix(p, ".kt") && !strings.HasSuffix(p, ".java") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		text := string(b)
		if !strings.Contains(text, "@SpringBootApplication") {
			return nil
		}
		pkg := ""
		rePkg := regexp.MustCompile(`(?m)^package\s+([a-zA-Z0-9_.]+)`)
		if m := rePkg.FindStringSubmatch(text); len(m) == 2 {
			pkg = m[1]
		}
		if strings.HasSuffix(p, ".kt") {
			if strings.Contains(text, "fun main(") {
				base := strings.TrimSuffix(filepath.Base(p), ".kt")
				cls := base + "Kt"
				if pkg != "" {
					found = pkg + "." + cls
				} else {
					found = cls
				}
				return filepath.SkipAll
			}
		}
		reCls := regexp.MustCompile(`class\s+([A-Za-z0-9_]+)`)
		if m := reCls.FindStringSubmatch(text); len(m) == 2 {
			if pkg != "" {
				found = pkg + "." + m[1]
			} else {
				found = m[1]
			}
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func stripConstraintsBlock(s string) string {
	for {
		idx := strings.Index(s, "constraints")
		if idx < 0 {
			return s
		}
		brace := strings.IndexByte(s[idx:], '{')
		if brace < 0 {
			return s
		}
		start := idx + brace
		end := findMatchingBrace(s, start)
		if end < 0 {
			return s
		}
		s = s[:idx] + s[end+1:]
	}
}

func extractNamedTaskBlock(s, taskName string) string {
	re := regexp.MustCompile(`(?:named|register)(?:<[^>]+>)?\(\s*"` + regexp.QuoteMeta(taskName) + `"\s*\)\s*\{`)
	loc := re.FindStringIndex(s)
	if loc == nil {
		return ""
	}
	start := loc[1] - 1
	end := findMatchingBrace(s, start)
	if end < 0 {
		return ""
	}
	return s[start+1 : end]
}

func extractBlock(s, name string) string {
	re := regexp.MustCompile(`(?m)(?:^|\.)` + regexp.QuoteMeta(name) + `\s*\{`)
	loc := re.FindStringIndex(s)
	if loc == nil {
		return ""
	}
	start := loc[1] - 1
	end := findMatchingBrace(s, start)
	if end < 0 {
		return ""
	}
	return s[start+1 : end]
}

func findMatchingBrace(s string, openIdx int) int {
	depth := 0
	inStr := false
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if c == '"' && (i == 0 || s[i-1] != '\\') {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractQuotedSet(block, field string) string {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(field) + `\.set\(\s*"([^"]+)"\s*\)`)
	if m := re.FindStringSubmatch(block); len(m) == 2 {
		return m[1]
	}
	return ""
}

func extractDirSet(block, field string) string {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(field) + `\.set\(([^)\n]+)\.(?:dir|file)\(\s*"([^"]+)"\s*\)`)
	if m := re.FindStringSubmatch(block); len(m) == 3 {
		if strings.Contains(m[1], "rootProject") {
			return "$ROOT/" + m[2]
		}
		return m[2]
	}
	return ""
}

// extractExternalCSS parses Gradle `externalCss.from(...)` calls, supporting:
//   - layout.projectDirectory.file("...") / rootProject.layout.projectDirectory.file("...")
//   - fileTree("dir") { include("pattern") }
func extractExternalCSS(block string) []string {
	var out []string
	reFrom := regexp.MustCompile(`externalCss\.from\s*\(`)
	for _, loc := range reFrom.FindAllStringIndex(block, -1) {
		openIdx := loc[1] - 1
		endIdx := findMatchingParen(block, openIdx)
		if endIdx < 0 {
			continue
		}
		expr := block[openIdx+1 : endIdx]
		if strings.Contains(expr, "fileTree") {
			reTree := regexp.MustCompile(`fileTree\(\s*"([^"]+)"\s*\)`)
			reInc := regexp.MustCompile(`include\(\s*"([^"]+)"\s*\)`)
			if tm := reTree.FindStringSubmatch(expr); len(tm) == 2 {
				base := strings.TrimRight(tm[1], "/")
				incs := reInc.FindAllStringSubmatch(expr, -1)
				if len(incs) == 0 {
					out = appendUnique(out, base+"/**/*.css")
				} else {
					for _, im := range incs {
						out = appendUnique(out, base+"/"+strings.TrimLeft(im[1], "/"))
					}
				}
			}
		} else if reFile := regexp.MustCompile(`([^(\n]+)\.(?:file|dir)\(\s*"([^"]+)"\s*\)`); true {
			if fm := reFile.FindStringSubmatch(expr); len(fm) == 3 {
				if strings.Contains(fm[1], "rootProject") {
					out = appendUnique(out, "$ROOT/"+fm[2])
				} else {
					out = appendUnique(out, fm[2])
				}
			}
		}
	}
	return out
}

func mergeUnique(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func extractBoolSet(block, field string) (bool, bool) {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(field) + `\.set\(\s*(true|false)\s*\)`)
	if m := re.FindStringSubmatch(block); len(m) == 2 {
		return m[1] == "true", true
	}
	return false, false
}

func extractStringListSet(block, field string) []string {
	re := regexp.MustCompile(`(?s)\b` + regexp.QuoteMeta(field) + `\.(?:set|addAll)\(\s*(?:listOf|setOf)\s*\(`)
	loc := re.FindStringIndex(block)
	if loc == nil {
		return nil
	}
	openIdx := loc[1] - 1
	endIdx := findMatchingParen(block, openIdx)
	if endIdx < 0 {
		return nil
	}
	var out []string
	for _, q := range reQuoted.FindAllStringSubmatch(block[openIdx+1:endIdx], -1) {
		out = append(out, q[1])
	}
	return out
}

func findMatchingParen(s string, openIdx int) int {
	depth := 0
	inStr := false
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if c == '"' && (i == 0 || s[i-1] != '\\') {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractMapOf(block, field string) map[string]string {
	re := regexp.MustCompile(`(?s)\b` + regexp.QuoteMeta(field) + `\.set\(\s*mapOf\((.*?)\)\s*\)`)
	m := re.FindStringSubmatch(block)
	if len(m) < 2 {
		return nil
	}
	rePair := regexp.MustCompile(`"([^"]+)"\s+to\s+"([^"]+)"`)
	out := make(map[string]string)
	for _, pm := range rePair.FindAllStringSubmatch(m[1], -1) {
		out[pm[1]] = pm[2]
	}
	return out
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}
	return append(slice, item)
}

func writeTomlList(sb *strings.Builder, key string, items []string) {
	sb.WriteString(key + " = [\n")
	for _, it := range items {
		sb.WriteString(fmt.Sprintf("  %q,\n", it))
	}
	sb.WriteString("]\n")
}

func writeTomlMap(sb *strings.Builder, key string, m map[string]string) {
	sb.WriteString(key + " = { ")
	keys := sortedKeys(m)
	for i, k := range keys {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(fmt.Sprintf("%q = %q", k, m[k]))
	}
	sb.WriteString(" }\n")
}

func readProps(path string) map[string]string {
	out := make(map[string]string)
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.IndexByte(line, '='); idx > 0 {
			out[strings.TrimSpace(line[:idx])] = strings.TrimSpace(line[idx+1:])
		}
	}
	return out
}

func expandGradleProps(s string, props map[string]string) string {
	if len(props) == 0 {
		return s
	}
	s = reGradPropExpr.ReplaceAllStringFunc(s, func(match string) string {
		m := reGradPropExpr.FindStringSubmatch(match)
		if len(m) == 2 {
			if v, ok := props[m[1]]; ok {
				return v
			}
		}
		return match
	})
	for k, v := range props {
		s = strings.ReplaceAll(s, "${"+k+"}", v)
		s = strings.ReplaceAll(s, "$"+k, v)
	}
	return s
}

var reKotlinDep = regexp.MustCompile(`\(\s*kotlin\(\s*"([^"]+)"\s*\)\s*\)`)

// expandKotlinDeps writes implementation(kotlin("reflect")) as a normal coordinate.
func expandKotlinDeps(text, version string) string {
	return reKotlinDep.ReplaceAllString(text, `("org.jetbrains.kotlin:kotlin-$1:`+version+`")`)
}
