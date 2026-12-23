package graph

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

type KSPOutput struct {
	KotlinDir   string
	JavaDir     string
	ResourceDir string
}

// RunModuleKSP runs KSP2 in-process inside SmieWorker for Thim, Riss, and/or generic [ksp] processors.
func RunModuleKSP(
	proj *config.Project,
	m *config.Module,
	ktSrcDirs []string,
	javaSrcDirs []string,
	cpJars []string,
	projectDepJars []string,
	abiInputs string,
	mavenHashes map[string]string,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) (*KSPOutput, []worker.Diagnostic, error) {
	hasThim := m.Thim != nil && m.Thim.Enabled
	hasRiss := m.Riss != nil && m.Riss.Enabled
	hasGeneric := m.KSP != nil && len(m.KSP.Processors) > 0
	if !hasThim && !hasRiss && !hasGeneric {
		return nil, nil, nil
	}

	safeMod := safeName(m.ID)
	kspBase := filepath.Join(proj.RootDir, ".smie", "ksp", safeMod)
	outKt := filepath.Join(kspBase, "kotlin")
	outJava := filepath.Join(kspBase, "java")
	outRes := filepath.Join(kspBase, "resources")
	outClasses := filepath.Join(kspBase, "classes")
	cachesDir := filepath.Join(proj.RootDir, ".smie", "ksp-caches", safeMod)

	// 1. Collect processor JARs & KSP2 runtime JARs
	var procRoots []string
	if hasThim {
		procRoots = append(procRoots, "no.beint.thim:compiler:"+proj.Thim)
	}
	if hasRiss {
		procRoots = append(procRoots, "no.beint.riss:compiler:"+proj.Riss)
	}
	if hasGeneric {
		for _, p := range m.KSP.Processors {
			if resolved, ok := proj.Dependencies[p]; ok {
				procRoots = append(procRoots, resolved)
			} else {
				procRoots = append(procRoots, p)
			}
		}
	}

	kspRuntimeRoots := []string{
		"com.google.devtools.ksp:symbol-processing-aa-embeddable:" + proj.KSP,
		"com.google.devtools.ksp:symbol-processing-common-deps:" + proj.KSP,
		"com.google.devtools.ksp:symbol-processing-api:" + proj.KSP,
		"org.jetbrains.kotlin:kotlin-stdlib:" + proj.Kotlin,
		"org.jetbrains.kotlinx:kotlinx-coroutines-core-jvm:1.11.0",
	}

	kspRuntimeCp, kspRuntimeHash := collectCpAndHash(kspRuntimeRoots, artifacts, closures)
	procCp, procHash := collectCpAndHash(procRoots, artifacts, closures)

	// 2. Build processor options + auxiliary inputs
	procOpts := make(map[string]string)
	extraInputHashes := make(map[string]string)

	if hasThim {
		t := m.Thim
		templatesDir := resolveRootOrMod(proj, m, t.Templates)
		messagesDir := resolveRootOrMod(proj, m, t.Messages)

		// Extract sibling project Spring MVC routes into external-routes.tsv (cached by abiInputs!)
		extRoutesFile := filepath.Join(proj.RootDir, ".smie", "thim", safeMod, "external-routes.tsv")
		extRoutesKeyFile := extRoutesFile + ".key"
		routesKey := abiInputs + "|" + strings.Join(projectDepJars, "|")
		needExtract := true
		if !noCache {
			if prev, err := os.ReadFile(extRoutesKeyFile); err == nil && string(prev) == routesKey {
				if _, err := os.Stat(extRoutesFile); err == nil {
					needExtract = false
				}
			}
		}
		if needExtract {
			if len(projectDepJars) > 0 {
				resp, err := pool.ExtractThimRoutes(projectDepJars, extRoutesFile)
				if err != nil {
					return nil, nil, fmt.Errorf("thim extract routes (%s): %w", m.ID, err)
				}
				if !resp.OK {
					return nil, resp.Diagnostics, fmt.Errorf("thim extract routes (%s): %s", m.ID, formatRespError(resp))
				}
			} else {
				_ = os.MkdirAll(filepath.Dir(extRoutesFile), 0o755)
				_ = os.WriteFile(extRoutesFile, []byte("thim-external-routes\t1\n"), 0o644)
			}
			_ = os.WriteFile(extRoutesKeyFile, []byte(routesKey), 0o644)
		}

		relMsg, _ := filepath.Rel(proj.RootDir, messagesDir)
		catalogID := proj.Name + "/" + filepath.ToSlash(relMsg)

		procOpts["thim.templates"] = templatesDir
		procOpts["thim.messages"] = messagesDir
		procOpts["thim.defaultLocale"] = t.DefaultLocale
		procOpts["thim.supportedLocales"] = strings.Join(t.SupportedLocales, ",")
		procOpts["thim.package"] = t.GeneratedPackage
		procOpts["thim.registry"] = t.RegistryName
		procOpts["thim.modelPackages"] = strings.Join(t.ModelPackages, ",")
		procOpts["thim.strictTemplates"] = fmt.Sprint(config.BoolVal(t.StrictTemplates, true))
		procOpts["thim.failOnUnusedMessages"] = fmt.Sprint(config.BoolVal(t.FailOnUnusedMessages, true))
		procOpts["thim.failOnUnusedFragments"] = fmt.Sprint(config.BoolVal(t.FailOnUnusedFragments, true))
		procOpts["thim.validateRoutes"] = fmt.Sprint(config.BoolVal(t.ValidateRoutes, true))
		procOpts["thim.generateRoutes"] = fmt.Sprint(t.GenerateRoutes)
		procOpts["thim.routesName"] = t.RoutesName
		procOpts["thim.generateMessages"] = fmt.Sprint(config.BoolVal(t.GenerateMessages, true))
		procOpts["thim.messagesName"] = t.MessagesName
		procOpts["thim.catalogId"] = catalogID
		procOpts["thim.trustedPaths"] = strings.Join(t.TrustedPaths, ",")
		procOpts["thim.strictModels"] = fmt.Sprint(config.BoolVal(t.StrictModels, true))
		procOpts["thim.forbiddenModelAnnotations"] = strings.Join(t.ForbiddenModelAnnotations, ",")
		procOpts["thim.externalRoutes"] = extRoutesFile

		th, _ := sc.HashDir(templatesDir)
		mh, _ := sc.HashDir(messagesDir)
		rh, _ := sc.HashFile(extRoutesFile)
		extraInputHashes["thim.templates"] = th
		extraInputHashes["thim.messages"] = mh
		extraInputHashes["thim.externalRoutes"] = rh
	}

	if hasRiss {
		r := m.Riss
		isCatalog := config.BoolVal(r.Catalog, true)
		procOpts["riss.package"] = r.GeneratedPackage
		procOpts["riss.catalog"] = fmt.Sprint(isCatalog)
		procOpts["riss.validation"] = fmt.Sprint(config.BoolVal(r.Validation, true))
		procOpts["riss.lint.requireValidRequestBody"] = fmt.Sprint(r.LintRequireValidReqBody)

		if isCatalog {
			cpFile := filepath.Join(proj.RootDir, ".smie", "riss", safeMod, "classpath.txt")
			_ = os.MkdirAll(filepath.Dir(cpFile), 0o755)
			_ = os.WriteFile(cpFile, []byte(strings.Join(cpJars, "\n")+"\n"), 0o644)

			reportFile := filepath.Join(proj.RootDir, ".smie", "riss", safeMod, "lint-violations.txt")
			bannedNames := make(map[string]string)
			for k, v := range r.LintBannedNames {
				bannedNames[k] = v
			}
			if r.LintBannedNamesFile != "" {
				bf := resolveRootOrMod(proj, m, r.LintBannedNamesFile)
				for k, v := range loadJavaProperties(bf) {
					bannedNames[k] = strings.ReplaceAll(v, ",", " or ")
				}
				bh, _ := sc.HashFile(bf)
				extraInputHashes["riss.bannedFile"] = bh
			}

			baselinePath := ""
			if r.LintBaseline != "" {
				baselinePath = resolveRootOrMod(proj, m, r.LintBaseline)
				blh, _ := sc.HashFile(baselinePath)
				extraInputHashes["riss.baseline"] = blh
			}

			procOpts["riss.registry"] = r.RegistryName
			procOpts["riss.validatorRegistry"] = r.ValidatorRegistryName
			procOpts["riss.specName"] = r.SpecName
			procOpts["riss.scanPackages"] = strings.Join(r.ScanPackages, ",")
			procOpts["riss.paths"] = strings.Join(r.Paths, ",")
			procOpts["riss.excludePaths"] = strings.Join(r.ExcludePaths, ",")
			procOpts["riss.title"] = r.Title
			procOpts["riss.version"] = r.Version
			procOpts["riss.strict"] = fmt.Sprint(config.BoolVal(r.Strict, true))
			procOpts["riss.classpathFile"] = cpFile
			procOpts["riss.lint.bannedNames"] = formatSortedPairs(bannedNames)
			procOpts["riss.lint.bannedNamePatterns"] = formatSortedPairs(r.LintBannedNamePatterns)
			procOpts["riss.lint.bannedSchemaSuffixes"] = strings.Join(r.LintBannedSchemaSuffixes, ",")
			procOpts["riss.lint.enumPattern"] = r.LintEnumPattern
			procOpts["riss.lint.formatBySuffix"] = formatSortedPairs(r.LintFormatBySuffix)
			procOpts["riss.lint.pageSchemaPrefix"] = r.LintPageSchemaPrefix
			procOpts["riss.lint.positiveIds"] = fmt.Sprint(r.LintPositiveIDs)
			procOpts["riss.lint.kebabPaths"] = fmt.Sprint(r.LintKebabPaths)
			procOpts["riss.lint.requireSummary"] = fmt.Sprint(r.LintRequireSummary)
			procOpts["riss.lint.requireAuthorization"] = fmt.Sprint(r.LintRequireAuthorization)
			procOpts["riss.lint.authorizationAnnotations"] = strings.Join(r.LintAuthorizationAnns, ",")
			procOpts["riss.lint.publicPaths"] = strings.Join(r.LintPublicPaths, ",")
			procOpts["riss.lint.baseline"] = baselinePath
			procOpts["riss.lint.report"] = reportFile
		}
	}

	if hasGeneric {
		for k, v := range m.KSP.Args {
			procOpts[k] = v
		}
	}

	// 3. Collect all source files for KSP2 cache key
	var existingKtRoots, existingJavaRoots []string
	var allSrcFiles []string
	for _, d := range ktSrcDirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			existingKtRoots = append(existingKtRoots, d)
			files, _ := cache.CollectFiles(d, []string{"."}, []string{".kt"})
			allSrcFiles = append(allSrcFiles, files...)
		}
	}
	for _, d := range javaSrcDirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			existingJavaRoots = append(existingJavaRoots, d)
			files, _ := cache.CollectFiles(d, []string{"."}, []string{".java"})
			allSrcFiles = append(allSrcFiles, files...)
		}
	}

	// Compute deterministic cache key
	components := map[string]string{
		"ksp":         "v1:" + proj.KSP + ":" + proj.Kotlin,
		"module":      m.ID,
		"runtime_cp":  kspRuntimeHash,
		"proc_cp":     procHash,
		"abi_inputs":  abiInputs,
		"maven_deps":  mavenHashesString(mavenHashes),
		"proc_opts":   stableOptsKey(procOpts),
	}
	for k, v := range extraInputHashes {
		components["extra:"+k] = v
	}

	cacheKey, err := sc.ComputeKeyFast(components, proj.RootDir, allSrcFiles)
	if err != nil {
		return nil, nil, err
	}

	if !noCache && store.GetDir(cacheKey, kspBase) {
		syncRissSpec(proj, safeMod, outRes, hasRiss)
		return &KSPOutput{KotlinDir: outKt, JavaDir: outJava, ResourceDir: outRes}, nil, nil
	}

	// 4. Prepare output dirs & invoke KSP2 inside warm SmieWorker
	_ = os.RemoveAll(kspBase)
	_ = os.RemoveAll(cachesDir)
	for _, d := range []string{outKt, outJava, outRes, outClasses, cachesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, nil, err
		}
	}

	if len(existingKtRoots) == 0 {
		emptyKt := filepath.Join(proj.RootDir, ".smie", "ksp-empty", safeMod)
		_ = os.MkdirAll(emptyKt, 0o755)
		existingKtRoots = []string{emptyKt}
	}

	langVer := kotlinLangVersion(proj.Kotlin)
	resp, err := pool.RunKSP(worker.KSPRequest{
		KSPRuntimeCp:      kspRuntimeCp,
		ProcessorCp:       procCp,
		ModuleName:        safeMod,
		SourceRoots:       existingKtRoots,
		JavaSourceRoots:   existingJavaRoots,
		Libraries:         cpJars,
		ProcessorOptions:  procOpts,
		ProjectBaseDir:    m.Dir,
		OutputBaseDir:     kspBase,
		CachesDir:         cachesDir,
		ClassOutputDir:    outClasses,
		KotlinOutputDir:   outKt,
		JavaOutputDir:     outJava,
		ResourceOutputDir: outRes,
		JDKHome:           worker.FindJavaHome(),
		LanguageVersion:   langVer,
		APIVersion:        langVer,
	})
	if err != nil {
		return nil, nil, err
	}
	if !resp.OK {
		return nil, resp.Diagnostics, fmt.Errorf("KSP failed (%s): %s", m.ID, formatRespError(resp))
	}

	_ = store.PutDir(cacheKey, kspBase)
	syncRissSpec(proj, safeMod, outRes, hasRiss)
	return &KSPOutput{KotlinDir: outKt, JavaDir: outJava, ResourceDir: outRes}, resp.Diagnostics, nil
}

func syncRissSpec(proj *config.Project, safeMod, outRes string, hasRiss bool) {
	if !hasRiss {
		return
	}
	specDir := filepath.Join(proj.RootDir, ".smie", "riss-spec", safeMod)
	_ = os.RemoveAll(specDir)
	_ = filepath.WalkDir(outRes, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() || !strings.HasSuffix(p, ".json") {
			return nil
		}
		rel, _ := filepath.Rel(outRes, p)
		dst := filepath.Join(specDir, rel)
		_ = os.MkdirAll(filepath.Dir(dst), 0o755)
		if b, err := os.ReadFile(p); err == nil {
			_ = os.WriteFile(dst, b, 0o644)
		}
		return nil
	})
}

func collectCpAndHash(roots []string, artifacts map[string]*maven.ResolvedArtifact, closures map[string][]string) ([]string, string) {
	seen := make(map[string]bool)
	var cp []string
	var parts []string
	for _, r := range roots {
		for _, ga := range closures[r] {
			if art, ok := artifacts[ga]; ok && art.Path != "" && !seen[art.Path] {
				seen[art.Path] = true
				cp = append(cp, art.Path)
				parts = append(parts, ga+"="+art.SHA256)
			}
		}
	}
	sort.Strings(cp)
	sort.Strings(parts)
	h := sha256.Sum256([]byte(strings.Join(parts, ";")))
	return cp, hex.EncodeToString(h[:])
}

func stableOptsKey(opts map[string]string) string {
	// Exclude volatile absolute temp paths (like classpathFile/report) from the hash key where content is hashed separately
	keys := make([]string, 0, len(opts))
	for k := range opts {
		if k == "riss.classpathFile" || k == "riss.lint.report" || k == "thim.externalRoutes" || k == "thim.templates" || k == "thim.messages" || k == "riss.lint.baseline" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(opts[k])
		sb.WriteByte('\n')
	}
	return sb.String()
}

func kotlinLangVersion(ver string) string {
	parts := strings.Split(ver, ".")
	if len(parts) >= 2 {
		return parts[0] + "." + parts[1]
	}
	return "2.1"
}

func formatSortedPairs(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, ",")
}

func loadJavaProperties(path string) map[string]string {
	out := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		idx := strings.IndexAny(line, "=:")
		if idx < 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if k != "" {
			out[k] = v
		}
	}
	return out
}
