package graph

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/worker"
)

type KSPOutput struct {
	KotlinDir   string
	JavaDir     string
	ResourceDir string

	// confirm is set when the code is only expected to be right, because the processors are still running. It waits for
	// them, puts what they generated in place, and says whether that is the same.
	confirm func() (same bool, diags []worker.Diagnostic, err error)
}

// RunModuleKSP runs KSP2 in-process inside SmieWorker for Thim, Riss, and/or generic [ksp] processors.
func RunModuleKSP(
	proj *config.Project,
	m *config.Module,
	ktSrcDirs []string,
	javaSrcDirs []string,
	cpJars []string,
	routeJars []string,
	routeKey string,
	abiInputs string,
	mavenKey string,
	tool Tool,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache, scratch bool,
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

	// 1. Collect processor JARs & KSP2 runtime JARs
	kspRuntimeCp, kspRuntimeHash, err := tool(kspTool(proj))
	if err != nil {
		return nil, nil, err
	}
	procCp, procHash, err := tool(processorTool(proj, m))
	if err != nil {
		return nil, nil, err
	}

	// 2. Build processor options + auxiliary inputs
	procOpts := make(map[string]string)
	extraInputHashes := make(map[string]string)
	var watchedDirs, watchedFiles []string

	if hasThim {
		t := m.Thim
		templatesDir := proj.Path(m, t.Templates)
		messagesDir := proj.Path(m, t.Messages)

		extRoutesFile := filepath.Join(proj.RootDir, ".smie", "thim", safeMod, "external-routes.tsv")
		if err := extractRoutes(pool, store, routeJars, routeKey, extRoutesFile, noCache); err != nil {
			return nil, nil, fmt.Errorf("module %s: %w", m.ID, err)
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

		for name, path := range map[string]string{"thim.templates": templatesDir, "thim.messages": messagesDir} {
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				continue // a module may have only one of them
			}
			watchedDirs = append(watchedDirs, path)
			if extraInputHashes[name], err = sc.HashDir(path); err != nil {
				return nil, nil, err
			}
		}
		if extraInputHashes["thim.externalRoutes"], err = sc.HashFile(extRoutesFile); err != nil {
			return nil, nil, err
		}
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
				bf := proj.Path(m, r.LintBannedNamesFile)
				names, err := loadJavaProperties(bf)
				if err != nil {
					return nil, nil, fmt.Errorf("module %s: %w", m.ID, err)
				}
				for k, v := range names {
					bannedNames[k] = strings.ReplaceAll(v, ",", " or ")
				}
				if extraInputHashes["riss.bannedFile"], err = sc.HashFile(bf); err != nil {
					return nil, nil, err
				}
				watchedFiles = append(watchedFiles, bf)
			}

			baselinePath := ""
			if r.LintBaseline != "" {
				baselinePath = proj.Path(m, r.LintBaseline)
				if extraInputHashes["riss.baseline"], err = sc.HashFile(baselinePath); err != nil {
					return nil, nil, err
				}
				watchedFiles = append(watchedFiles, baselinePath)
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
		for _, in := range m.KSP.Inputs {
			path := proj.Path(m, in)
			info, err := os.Stat(path)
			if err != nil {
				return nil, nil, fmt.Errorf("module %s: ksp input: %w", m.ID, err)
			}
			hash := sc.HashFile
			if info.IsDir() {
				hash, watchedDirs = sc.HashDir, append(watchedDirs, path)
			} else {
				watchedFiles = append(watchedFiles, path)
			}
			if extraInputHashes["ksp:"+in], err = hash(path); err != nil {
				return nil, nil, err
			}
		}
	}

	// 3. Collect all source files for KSP2 cache key
	var existingKtRoots, existingJavaRoots []string
	var allSrcFiles []string
	for _, d := range ktSrcDirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			existingKtRoots = append(existingKtRoots, d)
			files, err := cache.CollectFiles(d, []string{"."}, []string{".kt"})
			if err != nil {
				return nil, nil, err
			}
			allSrcFiles = append(allSrcFiles, files...)
		}
	}
	for _, d := range javaSrcDirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			existingJavaRoots = append(existingJavaRoots, d)
			files, err := cache.CollectFiles(d, []string{"."}, []string{".java"})
			if err != nil {
				return nil, nil, err
			}
			allSrcFiles = append(allSrcFiles, files...)
		}
	}

	// Compute deterministic cache key
	components := map[string]string{
		"ksp":        "v1:" + proj.KSP + ":" + proj.Kotlin,
		"module":     m.ID,
		"runtime_cp": kspRuntimeHash,
		"proc_cp":    procHash,
		"abi_inputs": abiInputs,
		"maven_deps": mavenKey,
		"proc_opts":  stableOptsKey(procOpts),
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

	// Thim and Riss look at declarations only, so an edit inside a function body can reuse what they generated before.
	// Other processors might read the source text. What ships is always generated from exactly its own sources, but the
	// compiler can start on the earlier code meanwhile.
	expected := false
	sameDeclarations := ""
	if !hasGeneric {
		if sameDeclarations, err = declarationsKey(sc, components, proj.RootDir, allSrcFiles); err != nil {
			return nil, nil, err
		}
		if earlier, ok := store.GetResult(sameDeclarations); ok && !noCache && store.GetDir(string(earlier), kspBase) {
			if !scratch {
				syncRissSpec(proj, safeMod, outRes, hasRiss)
				return &KSPOutput{KotlinDir: outKt, JavaDir: outJava, ResourceDir: outRes}, nil, nil
			}
			expected = true
		}
	}

	// 4. Generate into a fresh directory, then move the result into place
	tmp, err := TempDir(proj, "ksp")
	if err != nil {
		return nil, nil, err
	}
	running := false
	defer func() {
		if !running {
			os.RemoveAll(tmp)
		}
	}()
	outDir := filepath.Join(tmp, "out")
	for _, d := range []string{"out/kotlin", "out/java", "out/resources", "classes", "caches", "empty"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			return nil, nil, err
		}
	}
	jdk, err := worker.FindJDK()
	if err != nil {
		return nil, nil, err
	}

	if len(existingKtRoots) == 0 {
		existingKtRoots = []string{filepath.Join(tmp, "empty")}
	}

	if hasGeneric { // only now, so that the cache key does not depend on where the checkout is
		for k := range m.KSP.Args {
			procOpts[k] = strings.NewReplacer("$ROOT", proj.RootDir, "$MODULE", m.Dir).Replace(procOpts[k])
		}
	}
	langVer := kotlinLangVersion(proj.Kotlin)
	request := worker.KSPRequest{
		KSPRuntimeCp:      kspRuntimeCp,
		ProcessorCp:       procCp,
		ModuleName:        KotlinModuleName(proj, m),
		SourceRoots:       existingKtRoots,
		JavaSourceRoots:   existingJavaRoots,
		Libraries:         cpJars,
		ProcessorOptions:  procOpts,
		ProjectBaseDir:    m.Dir,
		OutputBaseDir:     outDir,
		CachesDir:         filepath.Join(tmp, "caches"),
		ClassOutputDir:    filepath.Join(tmp, "classes"),
		KotlinOutputDir:   filepath.Join(outDir, "kotlin"),
		JavaOutputDir:     filepath.Join(outDir, "java"),
		ResourceOutputDir: filepath.Join(outDir, "resources"),
		JDKHome:           jdk.Home,
		LanguageVersion:   langVer,
		APIVersion:        langVer,
	}
	finish := func(resp worker.Response, err error) ([]worker.Diagnostic, error) {
		if err != nil {
			return nil, err
		}
		if !resp.OK {
			return resp.Diagnostics, fmt.Errorf("KSP failed (%s): %s", m.ID, formatRespError(resp))
		}
		if err := sc.CheckUnchanged(append(allSrcFiles, watchedFiles...), watchedDirs...); err != nil {
			return nil, err
		}
		if err := store.Publish(cacheKey, outDir, kspBase, noCache); err != nil {
			return nil, err
		}
		if sameDeclarations != "" {
			store.Drop(sameDeclarations) // it may name an entry that is gone
			if err := store.PutResult(sameDeclarations, []byte(cacheKey)); err != nil {
				return nil, err
			}
		}
		syncRissSpec(proj, safeMod, outRes, hasRiss)
		return resp.Diagnostics, nil
	}
	out := &KSPOutput{KotlinDir: outKt, JavaDir: outJava, ResourceDir: outRes}
	if !expected {
		diags, err := finish(pool.RunKSP(request))
		if err != nil {
			return nil, diags, err
		}
		return out, diags, nil
	}
	var resp worker.Response
	var kspErr error
	done := make(chan struct{})
	running = true
	go func() {
		defer close(done)
		resp, kspErr = pool.RunKSP(request)
	}()
	out.confirm = func() (bool, []worker.Diagnostic, error) {
		<-done
		defer os.RemoveAll(tmp)
		same := kspErr == nil && resp.OK && sameFiles(outDir, kspBase)
		diags, err := finish(resp, kspErr)
		return same, diags, err
	}
	return out, nil, nil
}

// sameFiles says whether two directories hold the same files with the same contents.
func sameFiles(a, b string) bool {
	left, errA := cache.CollectFiles(a, []string{"."}, nil)
	right, errB := cache.CollectFiles(b, []string{"."}, nil)
	if errA != nil || errB != nil || len(left) != len(right) {
		return false
	}
	for _, path := range left {
		rel, err := filepath.Rel(a, path)
		if err != nil {
			return false
		}
		x, errX := os.ReadFile(path)
		y, errY := os.ReadFile(filepath.Join(b, rel))
		if errX != nil || errY != nil || !bytes.Equal(x, y) {
			return false
		}
	}
	return true
}

// extractRoutes writes the Spring MVC routes of other modules to a file, for Thim to check links and generate methods.
func extractRoutes(pool *worker.Pool, store *cache.Store, jars []string, key, out string, noCache bool) error {
	key = cache.Key("thim-routes", key)
	if !noCache && store.GetBlob(key, out) {
		return nil
	}
	// The worker writes next to the cached file and it is moved, because the target may be a read-only cached copy.
	tmp := out + ".new"
	resp, err := pool.ExtractThimRoutes(jars, tmp)
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("extract routes: %s", formatRespError(resp))
	}
	if noCache {
		store.Drop(key)
	}
	return errors.Join(store.PutBlob(key, tmp), cache.Copy(tmp, out), os.Remove(tmp))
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

func loadJavaProperties(path string) (map[string]string, error) {
	out := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return nil, err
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
	return out, sc.Err()
}
