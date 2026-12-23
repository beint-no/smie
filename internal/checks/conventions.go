package checks

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/worker"
)

var (
	reSLF4JInterp     = regexp.MustCompile(`\b(?:logger|log)\.(?:trace|debug|info|warn|error)\(\s*"[^"]*\$[a-zA-Z{]`)
	reSpringTx        = regexp.MustCompile(`@Transactional(?:EventListener)?\b|\b(?:TransactionTemplate|PlatformTransactionManager)\b`)
	reJavaOptional    = regexp.MustCompile(`^\s*import\s+java\.util\.Optional\b`)
	rePublicAPIUser   = regexp.MustCompile(`(?:^|[^.\w])user\s*\(\s*\)`)
	reStdoutPrintln   = regexp.MustCompile(`(?:^|[^.\w])println\s*\(`)
	rePlainValueProp  = regexp.MustCompile(`@Value\s*\([^)]*\)\s*(?:(?:private|internal|protected|public)\s+)?(?:val|var)\b`)
	webContextAllowed = map[string]bool{"web-app": true, "public-api": true, "admin-web": true, "admin-api": true, "slack": true}
)

// runConventionsCheck executes all 12 repository build convention checks (JDK 27 bytecode
// conventions + parallel Go source & dependency hygiene rules), CAS-cached per build inputs.
func runConventionsCheck(
	proj *config.Project,
	buildRes *graph.BuildResult,
	chk config.CheckConfig,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) error {
	requireAuth := chk.Config["require_controller_authorization"] == "true"

	h := cache.NewKey()
	h.Write([]byte(fmt.Sprintf("conventions:v2:auth=%v\n", requireAuth)))
	var jars []string
	for _, id := range buildRes.ModuleOrder {
		m := proj.Modules[id]
		h.Write([]byte("deps:" + id + "=" + strings.Join(m.ProjectDeps, ",") + "\n"))
		if mr := buildRes.Modules[id]; mr != nil && mr.JarPath != "" {
			jp := mr.JarPath
			if mr.CachedJarPath != "" {
				jp = mr.CachedJarPath
			}
			jars = append(jars, jp)
			h.Write([]byte("jar:" + id + "=" + mr.CacheKey + "\n"))
		}
		mainDir := filepath.Join(m.Dir, "src", "main")
		if dh, err := sc.HashDir(mainDir); err == nil {
			h.Write([]byte("src:" + id + "=" + dh + "\n"))
		}
	}
	cacheKey := hex.EncodeToString(h.Sum(nil))
	if !noCache && store.Passed(cacheKey) {
		return nil
	}

	var mu sync.Mutex
	var violations []string
	addViolation := func(v string) {
		mu.Lock()
		violations = append(violations, v)
		mu.Unlock()
	}

	var wg sync.WaitGroup

	// 1. Bytecode rules in warm SmieWorker (parallel JDK 27 ClassFile API)
	if len(jars) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := pool.VerifyBytecodeConventions(jars, requireAuth)
			if err != nil {
				addViolation("bytecode check error: " + err.Error())
				return
			}
			if !resp.OK && resp.Error != "" {
				addViolation(resp.Error)
			}
		}()
	}

	// 2. Module dependency hygiene (:web-context allowed only in web layer)
	for _, id := range proj.ModuleOrder {
		if webContextAllowed[id] {
			continue
		}
		m := proj.Modules[id]
		for _, dep := range m.ProjectDeps {
			if dep == "web-context" {
				addViolation(fmt.Sprintf("[no-web-context-in-domain] module %s must not depend on :web-context", id))
			}
		}
	}

	// 3. Parallel source file hygiene checks across all modules
	sem := make(chan struct{}, 16)
	for _, id := range proj.ModuleOrder {
		m := proj.Modules[id]
		mainDir := filepath.Join(m.Dir, "src", "main")
		if info, err := os.Stat(mainDir); err != nil || !info.IsDir() {
			continue
		}
		wg.Add(1)
		go func(mod *config.Module, dir string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			err := filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
				if err != nil || de.IsDir() {
					return err
				}
				ext := strings.ToLower(filepath.Ext(p))
				switch ext {
				case ".kt", ".java", ".sql", ".html", ".css", ".js":
				default:
					return nil
				}
				raw, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				rel, _ := filepath.Rel(proj.RootDir, p)
				rel = filepath.ToSlash(rel)

				// Rule: No UTF-8 BOM
				if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
					addViolation(fmt.Sprintf("[no-utf8-bom] %s contains a UTF-8 BOM", rel))
				}

				if ext != ".kt" {
					return nil
				}
				isPublicAPIKt := strings.HasPrefix(rel, "public-api/src/main/kotlin/")
				lines := strings.Split(string(raw), "\n")
				var codeOnly strings.Builder
				codeOnly.Grow(len(raw))
				for idx, line := range lines {
					trimmed := strings.TrimSpace(line)
					if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
						codeOnly.WriteByte('\n')
						continue
					}
					codeOnly.WriteString(line)
					codeOnly.WriteByte('\n')

					if reSpringTx.MatchString(line) {
						addViolation(fmt.Sprintf("[no-spring-transactional] %s:%d: use Vev Db instead of Spring @Transactional", rel, idx+1))
					}
					if isPublicAPIKt && rePublicAPIUser.MatchString(line) {
						addViolation(fmt.Sprintf("[no-public-api-user-call] %s:%d: use context().id instead of user() in public-api", rel, idx+1))
					}
					if reJavaOptional.MatchString(line) {
						addViolation(fmt.Sprintf("[no-java-optional] %s:%d: use Kotlin nullable types instead of java.util.Optional", rel, idx+1))
					}
					if reStdoutPrintln.MatchString(line) {
						addViolation(fmt.Sprintf("[no-stdout-println] %s:%d: use SLF4J structured logging instead of bare println()", rel, idx+1))
					}
				}
				stripped := codeOnly.String()
				for _, loc := range reSLF4JInterp.FindAllStringIndex(stripped, -1) {
					addViolation(fmt.Sprintf("[no-slf4j-interpolation] %s:%d: use {} placeholders instead of $ interpolation", rel, lineAt(stripped, loc[0])))
				}
				for _, loc := range rePlainValueProp.FindAllStringIndex(stripped, -1) {
					lineNum := lineAt(stripped, loc[0])
					if lineNum-1 < len(lines) && !strings.Contains(lines[lineNum-1], "@param:Value") {
						addViolation(fmt.Sprintf("[no-plain-value-property] %s:%d: annotate constructor-property with @param:Value", rel, lineNum))
					}
				}
				return nil
			})
			if err != nil {
				addViolation(err.Error())
			}
		}(m, mainDir)
	}

	wg.Wait()
	if len(violations) == 0 {
		_ = store.PutPassed(cacheKey)
		return nil
	}
	sort.Strings(violations)
	return fmt.Errorf("%s", strings.Join(violations, "\n"))
}

func lineAt(s string, offset int) int {
	line := 1
	for i := 0; i < offset && i < len(s); i++ {
		if s[i] == '\n' {
			line++
		}
	}
	return line
}
