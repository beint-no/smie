package worker

import (
	"archive/zip"
	"bufio"
	"cmp"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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

//go:embed SmieJavaClasses.java
var smieJavaClassesJava string

//go:embed SmieBytecodeTools.java
var smieBytecodeToolsJava string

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
	// Identifies the class path and settings Java is compiled with. When set, Java classes end up in StateDir/java,
	// and are kept while neither this, the Java sources nor the signatures of the module's Kotlin classes change.
	JavaKey string `json:"java_key"`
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
	session *session // nil until the first request, and after the shared worker went away
	err     error    // why no worker could be started
	seq     atomic.Int64
}

// session is one connection to a worker with the requests that wait for it.
type session struct {
	in  io.WriteCloser
	cmd *exec.Cmd // the private worker, nil for the shared one

	mu      sync.Mutex
	pending map[string]chan Response
	closed  bool
}

// NewPool returns a client for the worker that runs the Kotlin compiler found on compilerCp.
func NewPool(compilerCp []string, jobs int) *Pool {
	return &Pool{compilerCp: compilerCp, jobs: jobs}
}

func (p *Pool) connect() (*session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session == nil && p.err == nil {
		p.session, p.err = p.start()
	}
	return p.session, p.err
}

// drop forgets a session that ended, unless another request already replaced it.
func (p *Pool) drop(s *session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session == s {
		p.session = nil
	}
	_ = s.in.Close()
}

func newSession(in io.WriteCloser, out io.Reader, cmd *exec.Cmd) *session {
	s := &session{in: in, cmd: cmd, pending: make(map[string]chan Response)}
	go s.readLoop(out)
	return s
}

func (p *Pool) start() (*session, error) {
	jdk, err := FindJDK()
	if err != nil {
		return nil, err
	}
	code, err := compileTool("worker", workerSources, "")
	if err != nil {
		return nil, err
	}
	args := []string{
		// The compiler, KSP and the checks need far more than the default 240 MB for compiled code. When it is full the JVM
		// throws code away and runs interpreted.
		"-XX:ReservedCodeCacheSize=1g",
		"-XX:MetaspaceSize=1g",
		"-XX:+ExitOnOutOfMemoryError", // a worker that ran out of memory would fail every later build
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
			return nil, err
		}
		conn, err := connectOrStart(jdk, args, code, sock)
		if err != nil {
			return nil, err
		}
		return newSession(conn, conn, nil), nil
	}

	args = append(args, "-Dsmie.jobs="+strconv.Itoa(max(p.jobs, 1)), "-cp", code, "SmieWorker")
	cmd := exec.Command(jdk.Tool("java"), args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start SmieWorker: %w", err)
	}
	return newSession(stdin, stdout, cmd), nil
}

func (s *session) readLoop(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 128*1024*1024)
	for scanner.Scan() {
		var resp Response
		if json.Unmarshal(scanner.Bytes(), &resp) != nil {
			continue
		}
		s.mu.Lock()
		ch := s.pending[resp.ID]
		delete(s.pending, resp.ID)
		s.mu.Unlock()
		if ch != nil {
			ch <- resp
		}
	}
	scanErr := scanner.Err()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for id, ch := range s.pending {
		resp := lostResponse(id)
		if scanErr != nil {
			resp.Error = fmt.Sprintf("reading compiler worker output: %v", scanErr)
		}
		ch <- resp
	}
	clear(s.pending)
}

func lostResponse(id string) Response {
	return Response{ID: id, Error: "the compiler worker exited unexpectedly", lost: true}
}

func (s *session) send(id string, line []byte) Response {
	ch := make(chan Response, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return lostResponse(id)
	}
	s.pending[id] = ch
	if _, err := s.in.Write(line); err != nil {
		delete(s.pending, id)
		s.mu.Unlock()
		return lostResponse(id)
	}
	s.mu.Unlock()
	return <-ch
}

// call sends a request, and once more to a new worker when the shared one went away.
func (p *Pool) call(payload map[string]any) (Response, error) {
	id := strconv.FormatInt(p.seq.Add(1), 10)
	payload["id"] = id
	line, err := json.Marshal(payload)
	if err != nil {
		return Response{}, err
	}
	line = append(line, '\n')
	for retry := false; ; retry = true {
		s, err := p.connect()
		if err != nil {
			return Response{}, err
		}
		resp := s.send(id, line)
		if !resp.lost || retry || s.cmd != nil {
			return resp, nil
		}
		p.drop(s)
	}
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
		"java_key":            req.JavaKey,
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

func (p *Pool) GenerateSpringIndex(inputs []string, output string) (Response, error) {
	return p.call(map[string]any{
		"op":     "spring_index",
		"inputs": nonNil(inputs),
		"output": output,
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

// RunTool runs a main class from a library's own JARs in the worker. It is how Smie calls Vev, Thim and Pgway: the
// library says what is wrong by throwing, and that message is the error.
func (p *Pool) RunTool(classpath []string, mainClass string, args ...string) error {
	resp, err := p.JavaExec(classpath, mainClass, args)
	if err != nil || resp.OK {
		return err
	}
	if resp.Error == "" && len(resp.Diagnostics) > 0 {
		resp.Error = resp.Diagnostics[0].Message
	}
	return errors.New(cmp.Or(strings.TrimSpace(resp.Error), mainClass+" failed"))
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
	s := p.session
	p.session = nil
	p.mu.Unlock()
	if s == nil {
		return nil
	}
	_, _ = s.in.Write([]byte("{\"op\":\"shutdown\"}\n"))
	err := s.in.Close()
	if s.cmd != nil {
		return s.cmd.Wait()
	}
	return err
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

	var manifest strings.Builder
	manifest.WriteString("Manifest-Version: 1.0\nCreated-By: smie\nEnable-Native-Access: ALL-UNNAMED\n")
	for _, attr := range [][2]string{{"Main-Class", opts.Main}, {"Implementation-Title", opts.Title}, {"Implementation-Version", opts.Version}} {
		if attr[1] != "" {
			manifest.WriteString(attr[0] + ": " + attr[1] + "\n")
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
	_, _ = mw.Write([]byte(manifest.String()))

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
