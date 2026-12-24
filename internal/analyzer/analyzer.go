package analyzer

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/worker"
)

const analyzerCacheVersion = "smie-analyze:v1"

// Run executes both the JDK 27 bytecode static analyzer (inside warm SmieWorker) and
// the parallel Go Kotlin source analyzer, merging, mapping, filtering, and ranking findings.
func Run(opts Options) (*Report, error) {
	start := time.Now()
	if opts.Jobs <= 0 {
		opts.Jobs = 8
	}

	// Validate rule filters upfront
	if err := ValidateRules(opts.Rules); err != nil {
		return nil, err
	}
	if err := ValidateRules(opts.ExcludeRules); err != nil {
		return nil, err
	}

	enabled := resolveEnabledRules(opts.Rules, opts.ExcludeRules)

	ws, err := Discover(opts)
	if err != nil {
		return nil, err
	}

	// Effective subdir filters (include implicit subdir if invoked inside a submodule and no explicit module/subdir was passed)
	subdirs := normalizeSubdirs(opts.Subdirs)
	if len(subdirs) == 0 && len(opts.Modules) == 0 && ws.ImplicitSubdir != "" {
		subdirs = []string{ws.ImplicitSubdir}
	}

	scopeModules := resolveScopeModules(ws, opts.Modules, subdirs)

	// Index source files for: (1) Go Kotlin analysis, (2) bytecode SourceFile -> repo-relative path mapping
	srcIndex := buildSourceIndex(ws)

	// Select Kotlin files in scope
	var ktJobs []ktFileJob
	for _, m := range ws.Modules {
		if len(scopeModules) > 0 && !scopeModules[m.ID] {
			continue
		}
		for _, kf := range srcIndex.ktFilesByMod[m.ID] {
			if len(subdirs) > 0 && !matchesAnySubdir(kf.relPath, subdirs) {
				continue
			}
			ktJobs = append(ktJobs, kf)
		}
	}

	// Check CAS cache for smie.toml workspaces
	var cacheKey string
	var store *cache.Store
	if ws.Mode == "smie" && !opts.NoCache {
		store = cache.NewStore()
		sc := cache.LoadStatCache(ws.RootDir)
		cacheKey = computeAnalyzeCacheKey(ws, sc, enabled, scopeModules, subdirs)
		sc.Save()
		if cached, ok := readCachedReport(store, cacheKey); ok {
			cached.Cached = true
			cached.Root = ws.RootDir                              // another worktree may have filled the cache
			cached.OK = !ShouldFail(cached.Findings, opts.FailOn) // the run that filled the cache may have asked for something else
			cached.DurationMs = time.Since(start).Milliseconds()
			return cached, nil
		}
	}

	// Run bytecode analysis (in warm SmieWorker) and Kotlin source analysis in parallel!
	var (
		bcFindings  []worker.BytecodeFinding
		classesCnt  int
		bcDuration  int64
		bcErr       error
		ktFindings  []Finding
		ktFilesCnt  int
		ktDuration  int64
		ktErr       error
		modsNoClass int
	)

	var bcInputs []worker.AnalyzeModuleInput
	var enabledBytecode []string
	for _, r := range AllRules {
		if r.Engine == EngineBytecode && enabled[r.ID] {
			enabledBytecode = append(enabledBytecode, r.ID)
		}
	}
	for _, m := range ws.Modules {
		if len(m.ClassInputs) == 0 {
			if len(scopeModules) == 0 || scopeModules[m.ID] {
				modsNoClass++
			}
			continue
		}
		bcInputs = append(bcInputs, worker.AnalyzeModuleInput{
			ID:               m.ID,
			ClassInputs:      m.ClassInputs,
			GeneratedSources: m.GeneratedSources,
		})
	}

	var wg sync.WaitGroup

	// 1. Bytecode pass
	if len(enabledBytecode) > 0 && len(bcInputs) > 0 {
		wg.Go(func() {
			t0 := time.Now()
			// Use shared compiler-independent worker pool when no compilerCp is needed.
			pool := worker.NewPool(ws.CompilerCp, opts.Jobs)
			defer pool.Close()

			var scopeList []string
			if len(scopeModules) > 0 {
				for id := range scopeModules {
					scopeList = append(scopeList, id)
				}
				sort.Strings(scopeList)
			}
			resp, err := pool.Analyze(worker.AnalyzeRequest{
				Modules:        bcInputs,
				EnabledRules:   enabledBytecode,
				ScopeModules:   scopeList,
				ServiceClasses: ws.ServiceClasses,
			})
			bcDuration = time.Since(t0).Milliseconds()
			if err != nil {
				bcErr = err
				return
			}
			classesCnt = resp.ClassesAnalyzed
			bcFindings = resp.Findings
		})
	}

	// 2. Kotlin AST/source pass
	wg.Go(func() {
		t0 := time.Now()
		ktFindings, ktFilesCnt, ktErr = runKotlinAnalysis(ktJobs, enabled, opts.Jobs)
		ktDuration = time.Since(t0).Milliseconds()
	})

	wg.Wait()

	if bcErr != nil {
		return nil, bcErr
	}
	if ktErr != nil {
		return nil, ktErr
	}

	// Convert & map bytecode findings to real repo-relative source files, honoring @Suppress and inline fun verification
	srcCache := newSourceFileCache()
	var merged []Finding
	seen := make(map[string]bool)

	addUnique := func(f Finding) {
		key := fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s", f.Rule, f.File, f.Line, f.Symbol, f.Message)
		if !seen[key] {
			seen[key] = true
			merged = append(merged, f)
		}
	}

	for _, bf := range bcFindings {
		relPath, absPath := srcIndex.resolve(bf.Module, bf.ClassName, bf.SourceFile)
		if len(subdirs) > 0 && !matchesAnySubdir(relPath, subdirs) {
			continue
		}
		if srcCache.isSourceSuppressedOrInline(absPath, bf.Line, bf.Rule, bf.Symbol) {
			continue
		}
		meta := RulesByID[bf.Rule]
		sev := bf.Severity
		if sev == "" {
			sev = meta.Severity
		}
		addUnique(Finding{
			Rule:     bf.Rule,
			Severity: sev,
			Engine:   EngineBytecode,
			Module:   bf.Module,
			File:     relPath,
			Line:     bf.Line,
			Symbol:   bf.Symbol,
			Message:  bf.Message,
		})
	}
	for _, kf := range ktFindings {
		addUnique(kf)
	}

	SortFindings(merged)
	if merged == nil {
		merged = []Finding{}
	}
	counts, byRule := BuildSummaries(merged)

	modsAnalyzed := len(ws.Modules)
	if len(scopeModules) > 0 {
		modsAnalyzed = len(scopeModules)
	}

	report := &Report{
		OK:                  !ShouldFail(merged, opts.FailOn),
		Root:                ws.RootDir,
		Mode:                ws.Mode,
		DurationMs:          time.Since(start).Milliseconds(),
		BytecodeMs:          bcDuration,
		KotlinMs:            ktDuration,
		ModulesAnalyzed:     modsAnalyzed,
		ModulesWithoutClass: modsNoClass,
		ClassesAnalyzed:     classesCnt,
		KotlinFilesAnalyzed: ktFilesCnt,
		Counts:              counts,
		ByRule:              byRule,
		Findings:            merged,
	}

	if store != nil && cacheKey != "" {
		writeCachedReport(store, cacheKey, report)
	}
	return report, nil
}

func resolveEnabledRules(only, exclude []string) map[string]bool {
	enabled := make(map[string]bool, len(AllRules))
	if len(only) > 0 {
		for _, r := range only {
			enabled[r] = true
		}
	} else {
		for _, r := range AllRules {
			enabled[r.ID] = true
		}
	}
	for _, r := range exclude {
		delete(enabled, r)
	}
	return enabled
}

func normalizeSubdirs(raw []string) []string {
	var out []string
	for _, s := range raw {
		s = strings.Trim(filepath.ToSlash(strings.TrimSpace(s)), "/")
		if s != "" && s != "." {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func matchesAnySubdir(relPath string, subdirs []string) bool {
	p := strings.TrimPrefix(filepath.ToSlash(relPath), "./")
	for _, sd := range subdirs {
		if p == sd || strings.HasPrefix(p, sd+"/") {
			return true
		}
	}
	return false
}

func resolveScopeModules(ws *WorkspaceTarget, requestedModules, subdirs []string) map[string]bool {
	if len(requestedModules) == 0 && len(subdirs) == 0 {
		return nil
	}
	scope := make(map[string]bool)
	for _, rm := range requestedModules {
		clean := strings.TrimPrefix(strings.TrimSpace(rm), ":")
		if clean != "" {
			scope[clean] = true
		}
	}
	if len(subdirs) > 0 {
		for _, m := range ws.Modules {
			rel := strings.Trim(filepath.ToSlash(m.RelDir), "/")
			for _, sd := range subdirs {
				if rel == "." || rel == sd || strings.HasPrefix(rel, sd+"/") || strings.HasPrefix(sd, rel+"/") {
					scope[m.ID] = true
				}
			}
		}
	}
	return scope
}

// ===== Source File Index =====

type sourceIndex struct {
	rootDir      string
	byModPkgFile map[string]string // "mod\x00pkg/File.kt" -> relPath
	byModFile    map[string]string // "mod\x00File.kt" -> relPath
	byPkgFile    map[string]string // "pkg/File.kt" -> relPath
	relToAbs     map[string]string
	ktFilesByMod map[string][]ktFileJob
}

func buildSourceIndex(ws *WorkspaceTarget) *sourceIndex {
	idx := &sourceIndex{
		rootDir:      ws.RootDir,
		byModPkgFile: make(map[string]string),
		byModFile:    make(map[string]string),
		byPkgFile:    make(map[string]string),
		relToAbs:     make(map[string]string),
		ktFilesByMod: make(map[string][]ktFileJob),
	}

	for _, m := range ws.Modules {
		for _, sd := range m.SourceDirs {
			_ = filepath.WalkDir(sd, func(p string, de os.DirEntry, err error) error {
				if err != nil || de.IsDir() {
					return nil
				}
				name := de.Name()
				if !strings.HasSuffix(name, ".kt") && !strings.HasSuffix(name, ".java") {
					return nil
				}
				relToRoot, err := filepath.Rel(ws.RootDir, p)
				if err != nil {
					relToRoot = p
				}
				relToRoot = filepath.ToSlash(relToRoot)
				relToSrc, _ := filepath.Rel(sd, p)
				relToSrc = filepath.ToSlash(relToSrc)

				idx.byModPkgFile[m.ID+"\x00"+relToSrc] = relToRoot
				if _, exists := idx.byModFile[m.ID+"\x00"+name]; !exists {
					idx.byModFile[m.ID+"\x00"+name] = relToRoot
				}
				if _, exists := idx.byPkgFile[relToSrc]; !exists {
					idx.byPkgFile[relToSrc] = relToRoot
				}
				idx.relToAbs[relToRoot] = p

				if strings.HasSuffix(name, ".kt") {
					idx.ktFilesByMod[m.ID] = append(idx.ktFilesByMod[m.ID], ktFileJob{
						moduleID: m.ID,
						absPath:  p,
						relPath:  relToRoot,
					})
				}
				return nil
			})
		}
	}
	return idx
}

func (idx *sourceIndex) resolve(moduleID, internalClassName, sourceFile string) (relPath, absPath string) {
	pkg := ""
	if slash := strings.LastIndexByte(internalClassName, '/'); slash >= 0 {
		pkg = internalClassName[:slash]
	}
	if sourceFile != "" {
		pkgFile := sourceFile
		if pkg != "" {
			pkgFile = pkg + "/" + sourceFile
		}
		if r, ok := idx.byModPkgFile[moduleID+"\x00"+pkgFile]; ok {
			return r, idx.relToAbs[r]
		}
		if r, ok := idx.byModFile[moduleID+"\x00"+sourceFile]; ok {
			return r, idx.relToAbs[r]
		}
		if r, ok := idx.byPkgFile[pkgFile]; ok {
			return r, idx.relToAbs[r]
		}
		if pkg != "" {
			return pkg + "/" + sourceFile, ""
		}
		return sourceFile, ""
	}
	return strings.ReplaceAll(internalClassName, "/", ".") + ".class", ""
}

// ===== CAS Caching (for smie.toml workspaces) =====

func computeAnalyzeCacheKey(
	ws *WorkspaceTarget,
	sc *cache.StatCache,
	enabled map[string]bool,
	scopeModules map[string]bool,
	subdirs []string,
) string {
	h := cache.NewKey()
	h.Write([]byte(analyzerCacheVersion + "\n"))
	h.Write([]byte("worker=" + worker.CodeID() + "\n"))
	var ruleList []string
	for r := range enabled {
		ruleList = append(ruleList, r)
	}
	sort.Strings(ruleList)
	h.Write([]byte("rules=" + strings.Join(ruleList, ",") + "\n"))
	var scopeList []string
	for m := range scopeModules {
		scopeList = append(scopeList, m)
	}
	sort.Strings(scopeList)
	h.Write([]byte("scope=" + strings.Join(scopeList, ",") + "\n"))
	h.Write([]byte("subdirs=" + strings.Join(subdirs, ",") + "\n"))
	for _, m := range ws.Modules {
		h.Write([]byte("mod:" + m.ID + "=" + m.CacheKey + "\n"))
		for _, sd := range m.SourceDirs {
			if dh, err := sc.HashDir(sd); err == nil {
				h.Write([]byte("src:" + strings.TrimPrefix(sd, ws.RootDir+"/") + "=" + dh + "\n"))
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readCachedReport(store *cache.Store, key string) (*Report, bool) {
	raw, ok := store.GetResult(key)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, false
	}
	return &rep, true
}

func writeCachedReport(store *cache.Store, key string, rep *Report) {
	raw, err := json.Marshal(rep)
	if err != nil {
		return
	}
	_ = store.PutResult(key, raw)
}
