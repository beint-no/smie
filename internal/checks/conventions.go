package checks

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/worker"
)

var (
	reSLF4JInterp      = regexp.MustCompile(`\b(?:logger|log)\.(?:trace|debug|info|warn|error)\(\s*"[^"]*\$[a-zA-Z{]`)
	reSpringTx         = regexp.MustCompile(`@Transactional(?:EventListener)?\b|\b(?:TransactionTemplate|PlatformTransactionManager)\b`)
	reJavaOptional     = regexp.MustCompile(`^\s*import\s+java\.util\.Optional\b`)
	rePrintln          = regexp.MustCompile(`(?m)^[^/]*\bprintln\s*\(`)
	rePlainValueProp   = regexp.MustCompile(`@Value\s*\([^)]*\)\s*(?:(?:private|internal|protected|public)\s+)?(?:val|var)\b`)
	webContextAllowed  = map[string]bool{"web-app": true, "public-api": true, "admin-web": true, "admin-api": true, "slack": true}
)

// runConventionsCheck executes both JDK 27 bytecode conventions (SecurityFilterChain @Order,
// controller authorization, @Value backing fields) and parallel Go source hygiene rules.
func runConventionsCheck(proj *config.Project, buildRes *graph.BuildResult, chk config.CheckConfig, pool *worker.Pool) error {
	requireAuth := chk.Config["require_controller_authorization"] == "true"

	var jars []string
	for _, id := range buildRes.ModuleOrder {
		if mr := buildRes.Modules[id]; mr != nil && mr.JarPath != "" {
			jars = append(jars, mr.JarPath)
		}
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
			_ = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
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
					return nil
				}
				rel, _ := filepath.Rel(proj.RootDir, p)
				rel = filepath.ToSlash(rel)

				// Rule: No UTF-8 BOM
				if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
					addViolation(fmt.Sprintf("[no-utf8-bom] %s contains a UTF-8 BOM", rel))
				}

				if ext != ".kt" && ext != ".java" {
					return nil
				}
				lines := strings.Split(string(raw), "\n")
				for idx, line := range lines {
					trimmed := strings.TrimSpace(line)
					if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
						continue
					}
					if reSLF4JInterp.MatchString(line) {
						addViolation(fmt.Sprintf("[no-slf4j-interpolation] %s:%d: use {} placeholders instead of $ interpolation", rel, idx+1))
					}
					if reSpringTx.MatchString(line) {
						addViolation(fmt.Sprintf("[no-spring-transactional] %s:%d: use Vev Db instead of Spring @Transactional", rel, idx+1))
					}
					if ext == ".kt" {
						if reJavaOptional.MatchString(line) {
							addViolation(fmt.Sprintf("[no-java-optional] %s:%d: use Kotlin nullable types instead of java.util.Optional", rel, idx+1))
						}
						if rePlainValueProp.MatchString(line) && !strings.Contains(line, "@param:Value") {
							addViolation(fmt.Sprintf("[no-plain-value-property] %s:%d: annotate constructor-property with @param:Value", rel, idx+1))
						}
					}
				}
				return nil
			})
		}(m, mainDir)
	}

	wg.Wait()
	if len(violations) == 0 {
		return nil
	}
	sort.Strings(violations)
	return fmt.Errorf("%s", strings.Join(violations, "\n"))
}
