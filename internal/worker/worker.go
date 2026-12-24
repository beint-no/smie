package worker

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed SmieWorker.java
var smieWorkerJava string

//go:embed SmieIncremental.java
var smieIncrementalJava string

//go:embed SmieBytecodeTools.java
var smieBytecodeToolsJava string

//go:embed SmieCallGraphVerifier.java
var smieCallGraphVerifierJava string

//go:embed SmieThimChecks.java
var smieThimChecksJava string

//go:embed SmieAnalyzer.java
var smieAnalyzerJava string

type Diagnostic struct {
	Severity string `json:"severity"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Message  string `json:"message"`
}

type CompileRequest struct {
	ID                 string   `json:"id"`
	Op                 string   `json:"op"`
	KtFiles            []string `json:"kt_files"`
	JavaFiles          []string `json:"java_files"`
	Classpath          []string `json:"classpath"`
	ProcessorClasspath []string `json:"processor_classpath,omitempty"`
	KotlinArgs         []string `json:"kotlin_args"`
	JavacArgs          []string `json:"javac_args"`
	OutDir             string   `json:"out_dir"`
	ModuleName         string   `json:"module_name"`

	// Set to compile Kotlin incrementally. Its classes then end up in StateDir/classes instead of OutDir.
	StateDir  string   `json:"state_dir"`
	RootDir   string   `json:"root_dir"`
	Snapshots []string `json:"snapshots"`
}

type KSPRequest struct {
	KSPRuntimeCp      []string
	ProcessorCp       []string
	ModuleName        string
	SourceRoots       []string
	JavaSourceRoots   []string
	Libraries         []string
	ProcessorOptions  map[string]string
	ProjectBaseDir    string
	OutputBaseDir     string
	CachesDir         string
	ClassOutputDir    string
	KotlinOutputDir   string
	JavaOutputDir     string
	ResourceOutputDir string
	JDKHome           string
	LanguageVersion   string
	APIVersion        string
}

type VevRequest struct {
	ID    string   `json:"id"`
	Op    string   `json:"op"`
	VevCp []string `json:"vev_cp"`
	Args  []string `json:"args"`
}

type Response struct {
	ID          string          `json:"id"`
	OK          bool            `json:"ok"`
	Error       string          `json:"error,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics"`

	lost bool // the worker went away before it answered
}

type AnalyzeModuleInput struct {
	ID               string   `json:"id"`
	ClassInputs      []string `json:"class_inputs"`
	GeneratedSources []string `json:"generated_sources"`
}

type AnalyzeRequest struct {
	Modules        []AnalyzeModuleInput `json:"modules"`
	EnabledRules   []string             `json:"enabled_rules"`
	ScopeModules   []string             `json:"scope_modules"`
	ServiceClasses []string             `json:"service_classes"`
}

type BytecodeFinding struct {
	Rule       string `json:"rule"`
	Severity   string `json:"severity"`
	Module     string `json:"module"`
	ClassName  string `json:"class_name"`
	SourceFile string `json:"source_file"`
	Line       int    `json:"line"`
	Symbol     string `json:"symbol"`
	Message    string `json:"message"`
}

type AnalyzeResponse struct {
	ClassesAnalyzed int               `json:"classes_analyzed"`
	Findings        []BytecodeFinding `json:"findings"`
}

// Pool is a connection to the worker JVM all worktrees share, or to a private one when SMIE_NO_DAEMON=1.
type Pool struct {
	compilerCp []string
	jobs       int

	mu      sync.Mutex
	started bool
	cmd     *exec.Cmd
	conn    net.Conn
	stdin   io.WriteCloser
	pending map[string]chan Response
	seq     atomic.Int64
	err     error
}

// NewPool returns a client for the worker that runs the Kotlin compiler found on compilerCp.
func NewPool(compilerCp []string, jobs int) *Pool {
	return &Pool{compilerCp: compilerCp, jobs: jobs, pending: make(map[string]chan Response)}
}

func (p *Pool) ensureStarted() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return p.err
	}
	p.started = true
	p.err = p.start()
	return p.err
}

func (p *Pool) start() error {
	jdk, err := FindJDK()
	if err != nil {
		return err
	}
	code, err := compileTool("worker", workerSources, "")
	if err != nil {
		return err
	}
	args := []string{
		// The compiler, KSP and the checks need far more than the default 240 MB for compiled code. When it is full the JVM
		// throws code away and runs interpreted.
		"-XX:ReservedCodeCacheSize=1g",
		"-XX:MetaspaceSize=1g",
		"--sun-misc-unsafe-memory-access=allow",
		"-Dsmie.compiler.cp=" + strings.Join(p.compilerCp, string(os.PathListSeparator)),
	}

	if os.Getenv("SMIE_NO_DAEMON") == "1" {
		args = append([]string{"-Xmx6g", "-XX:+UseParallelGC"}, args...) // one build, so throughput is all that counts
	} else {
		// One worker holds the compilers of every worktree that builds at the same time. G1 is given a lot of the machine and
		// returns what it does not use after a few idle seconds. Parallel GC never does.
		args = append([]string{
			"-XX:MaxRAMPercentage=40", "-XX:+UseG1GC", "-XX:GCTimeRatio=9",
			"-XX:MinHeapFreeRatio=10", "-XX:MaxHeapFreeRatio=30", "-XX:G1PeriodicGCInterval=10000",
		}, args...)
		// Everything that decides how the worker behaves is in its address, so a changed compiler, JDK or worker gets a
		// new process while other worktrees keep using the old one.
		sum := sha256.Sum256([]byte(strings.Join(append(args, code, jdk.ID), "\x00")))
		sock, err := socketPath(hex.EncodeToString(sum[:8]))
		if err != nil {
			return err
		}
		conn, err := connectOrStart(jdk, args, code, sock)
		if err != nil {
			return err
		}
		p.conn, p.stdin = conn, conn
		go p.readLoop(conn)
		return nil
	}

	args = append(args, "-Dsmie.jobs="+strconv.Itoa(max(p.jobs, 1)), "-cp", code, "SmieWorker")
	cmd := exec.Command(jdk.Tool("java"), args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start SmieWorker: %w", err)
	}
	p.cmd, p.stdin = cmd, stdin
	go p.readLoop(stdout)
	return nil
}

func (p *Pool) readLoop(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 128*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var resp Response
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		p.mu.Lock()
		ch := p.pending[resp.ID]
		delete(p.pending, resp.ID)
		p.mu.Unlock()
		if ch != nil {
			ch <- resp
		}
	}
	p.mu.Lock()
	for id, ch := range p.pending {
		ch <- Response{ID: id, Error: "the compiler worker exited unexpectedly", lost: true}
		delete(p.pending, id)
	}
	p.mu.Unlock()
}

func (p *Pool) resetConnection() {
	p.mu.Lock()
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
	p.stdin = nil
	p.started = false
	p.err = nil
	p.mu.Unlock()
}

func (p *Pool) call(payload map[string]any) (Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := p.ensureStarted(); err != nil {
			return Response{}, err
		}
		id := strconv.FormatInt(p.seq.Add(1), 10)
		payload["id"] = id
		data, err := json.Marshal(payload)
		if err != nil {
			return Response{}, err
		}
		ch := make(chan Response, 1)

		p.mu.Lock()
		isSocket := p.conn != nil
		p.pending[id] = ch
		_, writeErr := p.stdin.Write(append(data, '\n'))
		if writeErr != nil {
			delete(p.pending, id)
			p.mu.Unlock()
			if attempt == 0 && isSocket {
				p.resetConnection()
				continue
			}
			return Response{}, writeErr
		}
		p.mu.Unlock()

		resp := <-ch
		if resp.lost && attempt == 0 && isSocket {
			p.resetConnection()
			continue
		}
		return resp, nil
	}
	return Response{}, fmt.Errorf("SmieWorker connection failed after retry")
}

func (p *Pool) Compile(req CompileRequest) (Response, error) {
	return p.call(map[string]any{
		"op":                  "compile",
		"kt_files":            nonNil(req.KtFiles),
		"java_files":          nonNil(req.JavaFiles),
		"classpath":           nonNil(req.Classpath),
		"processor_classpath": nonNil(req.ProcessorClasspath),
		"kotlin_args":         nonNil(req.KotlinArgs),
		"javac_args":          nonNil(req.JavacArgs),
		"out_dir":             req.OutDir,
		"module_name":         req.ModuleName,
		"state_dir":           req.StateDir,
		"root_dir":            req.RootDir,
		"snapshots":           nonNil(req.Snapshots),
	})
}

// SnapshotClasspath writes the signatures of a JAR, down to the members or only per class.
func (p *Pool) SnapshotClasspath(jar, output string, members bool) error {
	resp, err := p.call(map[string]any{"op": "snapshot", "input": jar, "output": output, "members": strconv.FormatBool(members)})
	if err == nil && !resp.OK {
		err = fmt.Errorf("snapshot %s: %s", jar, resp.Error)
	}
	return err
}

func (p *Pool) RunKSP(req KSPRequest) (Response, error) {
	opts := req.ProcessorOptions
	if opts == nil {
		opts = map[string]string{}
	}
	return p.call(map[string]any{
		"op":                  "ksp",
		"ksp_runtime_cp":      nonNil(req.KSPRuntimeCp),
		"processor_cp":        nonNil(req.ProcessorCp),
		"module_name":         req.ModuleName,
		"source_roots":        nonNil(req.SourceRoots),
		"java_source_roots":   nonNil(req.JavaSourceRoots),
		"libraries":           nonNil(req.Libraries),
		"processor_options":   opts,
		"project_base_dir":    req.ProjectBaseDir,
		"output_base_dir":     req.OutputBaseDir,
		"caches_dir":          req.CachesDir,
		"class_output_dir":    req.ClassOutputDir,
		"kotlin_output_dir":   req.KotlinOutputDir,
		"java_output_dir":     req.JavaOutputDir,
		"resource_output_dir": req.ResourceOutputDir,
		"jdk_home":            req.JDKHome,
		"language_version":    req.LanguageVersion,
		"api_version":         req.APIVersion,
	})
}

func (p *Pool) RunVev(vevCp, args []string) (Response, error) {
	return p.call(map[string]any{
		"op":     "vev",
		"vev_cp": nonNil(vevCp),
		"args":   nonNil(args),
	})
}

func (p *Pool) ExtractThimRoutes(inputs []string, output string) (Response, error) {
	return p.call(map[string]any{
		"op":     "thim_routes",
		"inputs": nonNil(inputs),
		"output": output,
	})
}

func (p *Pool) GenerateSpringIndex(inputs []string, output string) (Response, error) {
	return p.call(map[string]any{
		"op":     "spring_index",
		"inputs": nonNil(inputs),
		"output": output,
	})
}

func (p *Pool) VerifyVevUsage(inputs []string, queriesDir, pkg, cls, projDir string) (Response, error) {
	return p.call(map[string]any{
		"op":           "vev_verify_usage",
		"inputs":       nonNil(inputs),
		"queries_dir":  queriesDir,
		"package_name": pkg,
		"class_name":   cls,
		"project_dir":  projDir,
	})
}

func (p *Pool) VerifyBytecodeConventions(inputs []string, requireAuth bool) (Response, error) {
	return p.call(map[string]any{
		"op":           "verify_conventions",
		"inputs":       nonNil(inputs),
		"require_auth": fmt.Sprint(requireAuth),
	})
}

func (p *Pool) VerifyModuleDeps(specs []string) (Response, error) {
	return p.call(map[string]any{
		"op":    "verify_module_deps",
		"specs": nonNil(specs),
	})
}

func (p *Pool) VerifyCallGraph(inputs, prefixes, tenantBinders []string, forbidTx, forbidIO bool) (Response, error) {
	return p.call(map[string]any{
		"op":                   "verify_call_graph",
		"inputs":               nonNil(inputs),
		"prefixes":             nonNil(prefixes),
		"tenant_binders":       nonNil(tenantBinders),
		"forbid_transactional": fmt.Sprint(forbidTx),
		"forbid_external_io":   fmt.Sprint(forbidIO),
	})
}

func (p *Pool) VerifyThimMessageUsage(inputs []string) (Response, error) {
	return p.call(map[string]any{
		"op":     "thim_message_usage",
		"inputs": nonNil(inputs),
	})
}

func (p *Pool) VerifyThimIconUsage(inputs []string) (Response, error) {
	return p.call(map[string]any{
		"op":     "thim_icon_usage",
		"inputs": nonNil(inputs),
	})
}

func (p *Pool) VerifyThimCssUsage(rootDir string, cssFiles, usageFiles, moduleSpecs []string) (Response, error) {
	return p.call(map[string]any{
		"op":           "thim_css_usage",
		"root_dir":     rootDir,
		"css_files":    nonNil(cssFiles),
		"usage_files":  nonNil(usageFiles),
		"module_specs": nonNil(moduleSpecs),
	})
}

func (p *Pool) VerifyThimIdReferences(rootDir string, usageFiles, moduleSpecs []string) (Response, error) {
	return p.call(map[string]any{
		"op":           "thim_id_references",
		"root_dir":     rootDir,
		"usage_files":  nonNil(usageFiles),
		"module_specs": nonNil(moduleSpecs),
	})
}

func (p *Pool) Analyze(req AnalyzeRequest) (AnalyzeResponse, error) {
	mods := make([]map[string]any, len(req.Modules))
	for i, m := range req.Modules {
		mods[i] = map[string]any{
			"id":                m.ID,
			"class_inputs":      nonNil(m.ClassInputs),
			"generated_sources": nonNil(m.GeneratedSources),
		}
	}
	resp, err := p.call(map[string]any{
		"op":              "analyze",
		"modules":         mods,
		"enabled_rules":   nonNil(req.EnabledRules),
		"scope_modules":   nonNil(req.ScopeModules),
		"service_classes": nonNil(req.ServiceClasses),
	})
	if err != nil {
		return AnalyzeResponse{}, err
	}
	if !resp.OK {
		return AnalyzeResponse{}, fmt.Errorf("bytecode analyzer failed: %s", resp.Error)
	}
	var out AnalyzeResponse
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &out); err != nil {
			return AnalyzeResponse{}, fmt.Errorf("decode analyzer response: %w", err)
		}
	}
	return out, nil
}

func (p *Pool) JavaExec(classpath []string, mainClass string, args []string) (Response, error) {
	return p.call(map[string]any{
		"op":         "java_exec",
		"classpath":  nonNil(classpath),
		"main_class": mainClass,
		"args":       nonNil(args),
	})
}

func (p *Pool) Close() error {
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		return nil
	}
	conn := p.conn
	stdin := p.stdin
	cmd := p.cmd
	p.mu.Unlock()

	if conn != nil {
		_, _ = conn.Write([]byte("{\"op\":\"shutdown\"}\n"))
		return conn.Close()
	}
	if cmd == nil {
		return nil
	}
	_, _ = stdin.Write([]byte("{\"op\":\"shutdown\"}\n"))
	_ = stdin.Close()
	return cmd.Wait()
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// JarOptions describes a JAR beyond its classes and resources.
type JarOptions struct {
	Main, Title, Version string
	Compress             bool
	Paths                map[string]string // extra files and directories, and where they go in the JAR
}

// PackageJar packs classesDir, resourceDirs (honoring exclusions), and extraDirs into an uncompressed deterministic JAR.
func PackageJar(outJar string, classesDirs []string, resourceDirs []string, resourceExcludes []string, extraResourceDirs []string, opts JarOptions) error {
	if err := os.MkdirAll(filepath.Dir(outJar), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", outJar, time.Now().UnixNano())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := newJarWriter(f)

	seen := make(map[string]bool)
	fixedTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	manifest := "Manifest-Version: 1.0\nCreated-By: smie\nEnable-Native-Access: ALL-UNNAMED\n"
	for _, attr := range [][2]string{{"Main-Class", opts.Main}, {"Implementation-Title", opts.Title}, {"Implementation-Version", opts.Version}} {
		if attr[1] != "" {
			manifest += attr[0] + ": " + attr[1] + "\n"
		}
	}
	method := zip.Store
	if opts.Compress {
		method = zip.Deflate
	}
	seen["META-INF/MANIFEST.MF"] = true
	hdr := &zip.FileHeader{
		Name:     "META-INF/MANIFEST.MF",
		Method:   method, // Maven Central reads JARs as a stream, which cannot work for uncompressed entries
		Modified: fixedTime,
	}
	mw, err := zw.CreateHeader(hdr)
	if err != nil {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	_, _ = mw.Write([]byte(manifest))

	isExcluded := func(relSlash string) bool {
		for _, pat := range resourceExcludes {
			pat = filepath.ToSlash(strings.TrimPrefix(pat, "/"))
			if strings.HasSuffix(pat, "/") && strings.HasPrefix(relSlash, pat) {
				return true
			}
			if matched, _ := filepath.Match(pat, relSlash); matched {
				return true
			}
			if strings.HasPrefix(relSlash, pat+"/") {
				return true
			}
		}
		return false
	}

	// addTrees adds the files of several directories, or a single file, in one sorted sequence.
	addTrees := func(roots []string, checkExcludes bool, prefix string) error {
		var names []string
		paths := make(map[string]string)
		for _, root := range roots {
			info, err := os.Stat(root)
			if root == "" || err != nil {
				continue
			}
			if !info.IsDir() {
				names, paths[prefix] = append(names, prefix), root
				continue
			}
			err = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
				if err != nil || de.IsDir() {
					return err
				}
				rel, err := filepath.Rel(root, p)
				if name := path.Join(prefix, filepath.ToSlash(rel)); err == nil && paths[name] == "" {
					paths[name] = p
					names = append(names, name)
				}
				return err
			})
			if err != nil {
				return err
			}
		}
		sort.Strings(names)
		for _, zipName := range names {
			p := paths[zipName]
			if checkExcludes && isExcluded(zipName) {
				continue
			}
			if seen[zipName] {
				continue
			}
			seen[zipName] = true
			fh := &zip.FileHeader{
				Name:     zipName,
				Method:   method,
				Modified: fixedTime,
			}
			w, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(w, in)
			in.Close()
			if copyErr != nil {
				return copyErr
			}
		}
		return nil
	}

	if err := addTrees(classesDirs, false, ""); err != nil {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	for _, rd := range extraResourceDirs {
		if err := addTrees([]string{rd}, false, ""); err != nil {
			zw.Close()
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	for _, from := range slices.Sorted(maps.Keys(opts.Paths)) {
		if err := addTrees([]string{from}, false, opts.Paths[from]); err != nil {
			zw.Close()
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	for _, rd := range resourceDirs {
		if err := addTrees([]string{rd}, true, ""); err != nil {
			zw.Close()
			f.Close()
			os.Remove(tmp)
			return err
		}
	}

	if err := zw.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, outJar)
}
