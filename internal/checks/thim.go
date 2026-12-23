package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/worker"
)

var thimUsageExts = map[string]bool{
	".html": true, ".htm": true,
	".java": true, ".kt": true, ".kts": true,
	".js": true, ".jsx": true, ".mjs": true, ".cjs": true,
	".ts": true, ".tsx": true,
}

func hasAnyThimModule(proj *config.Project, buildRes *graph.BuildResult) bool {
	for _, id := range buildRes.ModuleOrder {
		if m := proj.Modules[id]; m != nil && m.Thim != nil && m.Thim.Enabled {
			return true
		}
	}
	return false
}

func collectBuiltJarsAndKey(buildRes *graph.BuildResult, salt string) ([]string, string) {
	h := sha256.New()
	h.Write([]byte(salt + "\n"))
	var jars []string
	for _, id := range buildRes.ModuleOrder {
		if mr := buildRes.Modules[id]; mr != nil && mr.JarPath != "" {
			jp := mr.JarPath
			if mr.CachedJarPath != "" {
				jp = mr.CachedJarPath
			}
			jars = append(jars, jp)
			h.Write([]byte(id + "=" + mr.CacheKey + "\n"))
		}
	}
	return jars, hex.EncodeToString(h.Sum(nil))
}

func runThimMessageUsage(buildRes *graph.BuildResult, store *cache.Store, pool *worker.Pool, noCache bool) error {
	jars, ck := collectBuiltJarsAndKey(buildRes, "thim-message-usage:v1")
	if len(jars) == 0 {
		return nil
	}
	if !noCache && store.HasTestPass(ck) {
		return nil
	}
	resp, err := pool.VerifyThimMessageUsage(jars)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("%s", resp.Error)
		}
		return fmt.Errorf("thim message usage check failed")
	}
	_ = store.PutTestPass(ck, []byte("ok"))
	return nil
}

func runThimIconUsage(buildRes *graph.BuildResult, store *cache.Store, pool *worker.Pool, noCache bool) error {
	jars, ck := collectBuiltJarsAndKey(buildRes, "thim-icon-usage:v1")
	if len(jars) == 0 {
		return nil
	}
	if !noCache && store.HasTestPass(ck) {
		return nil
	}
	resp, err := pool.VerifyThimIconUsage(jars)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("%s", resp.Error)
		}
		return fmt.Errorf("thim icon usage check failed")
	}
	_ = store.PutTestPass(ck, []byte("ok"))
	return nil
}

type thimAssetInputs struct {
	cssFiles    []string
	usageFiles  []string
	moduleSpecs []string
	extraFiles  []string // external CSS + templates (for cache hashing)
}

func collectThimAssetInputs(proj *config.Project) thimAssetInputs {
	var out thimAssetInputs
	cssSeen := make(map[string]bool)
	usageSeen := make(map[string]bool)
	extraSeen := make(map[string]bool)

	addUsageDir := func(dir string) {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return
		}
		_ = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if de.IsDir() {
				if de.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if thimUsageExts[strings.ToLower(filepath.Ext(de.Name()))] && !usageSeen[p] {
				usageSeen[p] = true
				out.usageFiles = append(out.usageFiles, p)
			}
			return nil
		})
	}

	// Collect src/main usage files across all workspace modules
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		addUsageDir(filepath.Join(m.Dir, "src", "main"))
	}

	// Collect per-Thim-module CSS, external CSS, templates, and specs
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		if m.Thim == nil || !m.Thim.Enabled {
			continue
		}
		t := m.Thim
		failUnusedCSS := config.BoolVal(t.FailOnUnusedCSS, true)
		failUnusedVars := config.BoolVal(t.FailOnUnusedCSSVariables, true)
		failUnstyled := config.BoolVal(t.FailOnUnstyledCSS, true)
		failBrokenIDs := config.BoolVal(t.FailOnBrokenIDReferences, true)

		for _, u := range t.CSSUsage {
			addUsageDir(resolveThimPath(proj, m, u))
		}

		cssDir := resolveThimPath(proj, m, t.CSS)
		localCSS := collectCSSFiles(cssDir, true)
		if failUnusedCSS {
			for _, f := range localCSS {
				if !cssSeen[f] {
					cssSeen[f] = true
					out.cssFiles = append(out.cssFiles, f)
				}
			}
		}

		var extCSS []string
		extSeenMod := make(map[string]bool)
		for _, pat := range t.ExternalCSS {
			for _, f := range expandExternalCSSPattern(proj, m, pat) {
				if !extSeenMod[f] {
					extSeenMod[f] = true
					extCSS = append(extCSS, f)
				}
				if !extraSeen[f] {
					extraSeen[f] = true
					out.extraFiles = append(out.extraFiles, f)
				}
			}
		}
		sort.Strings(extCSS)

		tplDir := resolveThimPath(proj, m, t.Templates)
		tplFiles := collectHTMLFiles(tplDir)
		for _, f := range tplFiles {
			if !extraSeen[f] {
				extraSeen[f] = true
				out.extraFiles = append(out.extraFiles, f)
			}
		}

		// Runtime CSS classes: include "icon" automatically when templates/icons/*.svg exists
		rtClasses := append([]string{}, t.RuntimeCSSClasses...)
		if hasIconSVGs(tplDir) {
			rtClasses = appendUniqueStr(rtClasses, "icon")
		}
		sort.Strings(rtClasses)

		rtIDs := append([]string{}, t.RuntimeIDs...)
		sort.Strings(rtIDs)
		ignoredVars := append([]string{}, t.IgnoredCSSVariablePrefixes...)
		sort.Strings(ignoredVars)
		checkedPrefixes := append([]string{}, t.CheckedCSSClassPrefixes...)
		sort.Strings(checkedPrefixes)

		relDir := filepath.ToSlash(m.RelDir)
		spec := strings.Join([]string{
			id,
			relDir,
			fmt.Sprint(failUnusedCSS),
			fmt.Sprint(failUnusedVars),
			fmt.Sprint(failUnstyled),
			fmt.Sprint(failBrokenIDs),
			strings.Join(rtClasses, ","),
			strings.Join(rtIDs, ","),
			strings.Join(ignoredVars, ","),
			strings.Join(checkedPrefixes, ","),
			strings.Join(localCSS, "|"),
			strings.Join(extCSS, "|"),
			strings.Join(tplFiles, "|"),
		}, "\t")
		out.moduleSpecs = append(out.moduleSpecs, spec)
	}

	sort.Strings(out.cssFiles)
	sort.Strings(out.usageFiles)
	sort.Strings(out.extraFiles)
	return out
}

func runThimCssUsage(proj *config.Project, inputs thimAssetInputs, store *cache.Store, sc *cache.StatCache, pool *worker.Pool, noCache bool) error {
	if len(inputs.moduleSpecs) == 0 {
		return nil
	}
	h := sha256.New()
	h.Write([]byte("thim-css-usage:v1\n"))
	for _, sp := range inputs.moduleSpecs {
		h.Write([]byte("spec:" + sp + "\n"))
	}
	for _, f := range inputs.cssFiles {
		fh, _ := sc.HashFile(f)
		h.Write([]byte("css:" + f + "=" + fh + "\n"))
	}
	for _, f := range inputs.extraFiles {
		fh, _ := sc.HashFile(f)
		h.Write([]byte("ext:" + f + "=" + fh + "\n"))
	}
	for _, f := range inputs.usageFiles {
		fh, _ := sc.HashFile(f)
		h.Write([]byte("use:" + f + "=" + fh + "\n"))
	}
	ck := hex.EncodeToString(h.Sum(nil))
	if !noCache && store.HasTestPass(ck) {
		return nil
	}

	resp, err := pool.VerifyThimCssUsage(proj.RootDir, inputs.cssFiles, inputs.usageFiles, inputs.moduleSpecs)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("%s", resp.Error)
		}
		return fmt.Errorf("thim CSS usage check failed")
	}
	_ = store.PutTestPass(ck, []byte("ok"))
	return nil
}

func runThimIdReferences(proj *config.Project, inputs thimAssetInputs, store *cache.Store, sc *cache.StatCache, pool *worker.Pool, noCache bool) error {
	if len(inputs.moduleSpecs) == 0 {
		return nil
	}
	h := sha256.New()
	h.Write([]byte("thim-id-references:v1\n"))
	for _, sp := range inputs.moduleSpecs {
		h.Write([]byte("spec:" + sp + "\n"))
	}
	for _, f := range inputs.usageFiles {
		fh, _ := sc.HashFile(f)
		h.Write([]byte("use:" + f + "=" + fh + "\n"))
	}
	ck := hex.EncodeToString(h.Sum(nil))
	if !noCache && store.HasTestPass(ck) {
		return nil
	}

	resp, err := pool.VerifyThimIdReferences(proj.RootDir, inputs.usageFiles, inputs.moduleSpecs)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("%s", resp.Error)
		}
		return fmt.Errorf("thim ID reference check failed")
	}
	_ = store.PutTestPass(ck, []byte("ok"))
	return nil
}

func resolveThimPath(proj *config.Project, m *config.Module, raw string) string {
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	if strings.HasPrefix(raw, "$ROOT/") {
		return filepath.Clean(filepath.Join(proj.RootDir, strings.TrimPrefix(raw, "$ROOT/")))
	}
	return filepath.Clean(filepath.Join(m.Dir, raw))
}

func collectCSSFiles(dir string, skipVendor bool) []string {
	info, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		if strings.HasSuffix(strings.ToLower(dir), ".css") {
			return []string{dir}
		}
		return nil
	}
	var out []string
	_ = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if de.IsDir() {
			n := strings.ToLower(de.Name())
			if n == "node_modules" || (skipVendor && n == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(strings.ToLower(de.Name()), ".css") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func collectHTMLFiles(dir string) []string {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(de.Name()))
		if ext == ".html" || ext == ".htm" {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func hasIconSVGs(tplDir string) bool {
	iconDir := filepath.Join(tplDir, "icons")
	entries, err := os.ReadDir(iconDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".svg") {
			return true
		}
	}
	return false
}

// expandExternalCSSPattern supports concrete files, directories, single-star globs, and recursive `**` globs.
func expandExternalCSSPattern(proj *config.Project, m *config.Module, raw string) []string {
	abs := resolveThimPath(proj, m, raw)
	if !strings.ContainsAny(abs, "*?[") {
		if info, err := os.Stat(abs); err == nil {
			if info.IsDir() {
				return collectCSSFiles(abs, false)
			}
			return []string{abs}
		}
		return nil
	}
	slash := filepath.ToSlash(abs)
	if !strings.Contains(slash, "**") {
		matches, _ := filepath.Glob(abs)
		sort.Strings(matches)
		return matches
	}
	// Split at first wildcard segment so we walk from the static prefix directory
	parts := strings.Split(slash, "/")
	prefixEnd := 0
	for i, part := range parts {
		if strings.ContainsAny(part, "*?[") {
			break
		}
		prefixEnd = i + 1
	}
	walkRoot := strings.Join(parts[:prefixEnd], "/")
	if walkRoot == "" {
		walkRoot = "/"
	}
	relPat := strings.Join(parts[prefixEnd:], "/")
	var matched []string
	_ = filepath.WalkDir(filepath.FromSlash(walkRoot), func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(filepath.FromSlash(walkRoot), p)
		if rerr != nil {
			return nil
		}
		if matchDoublestar(relPat, filepath.ToSlash(rel)) {
			matched = append(matched, p)
		}
		return nil
	})
	sort.Strings(matched)
	return matched
}

func matchDoublestar(pattern, path string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

func matchSegs(pat, segs []string) bool {
	if len(pat) == 0 {
		return len(segs) == 0
	}
	if pat[0] == "**" {
		if matchSegs(pat[1:], segs) {
			return true
		}
		if len(segs) > 0 {
			return matchSegs(pat, segs[1:])
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	ok, err := filepath.Match(pat[0], segs[0])
	if err != nil || !ok {
		return false
	}
	return matchSegs(pat[1:], segs[1:])
}

func appendUniqueStr(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}
