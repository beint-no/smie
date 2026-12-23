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
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/beint-no/smie/internal/maven"
)

//go:embed SmieWorker.java
var smieWorkerJava string

//go:embed SmieBytecodeTools.java
var smieBytecodeToolsJava string

//go:embed SmieCallGraphVerifier.java
var smieCallGraphVerifierJava string

//go:embed SmieThimChecks.java
var smieThimChecksJava string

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
	ID          string       `json:"id"`
	OK          bool         `json:"ok"`
	Error       string       `json:"error,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// CompileResponse is kept as an alias for compatibility.
type CompileResponse = Response

// Pool manages a connection to the shared stateless Unix-socket SmieWorker JVM
// (or an ephemeral stdin/stdout SmieWorker when SMIE_NO_DAEMON=1).
type Pool struct {
	kotlinVersion string
	repos         []string
	jobs          int

	mu      sync.Mutex
	started bool
	cmd     *exec.Cmd
	conn    net.Conn
	stdin   io.WriteCloser
	pending map[string]chan Response
	seq     atomic.Int64
	err     error
}

func NewPool(kotlinVersion string, repos []string, jobs int) *Pool {
	return &Pool{
		kotlinVersion: kotlinVersion,
		repos:         repos,
		jobs:          jobs,
		pending:       make(map[string]chan Response),
	}
}

func (p *Pool) ensureStarted() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return p.err
	}
	p.started = true

	workerDir, err := ensureWorkerCompiled()
	if err != nil {
		p.err = err
		return err
	}

	res := maven.NewResolver(p.repos)
	arts, _, err := res.ResolveAll([]string{"org.jetbrains.kotlin:kotlin-compiler-embeddable:" + p.kotlinVersion}, nil)
	if err != nil {
		p.err = fmt.Errorf("resolve kotlin-compiler-embeddable:%s: %w", p.kotlinVersion, err)
		return p.err
	}
	var cpPaths []string
	for _, a := range arts {
		if a.Path != "" {
			cpPaths = append(cpPaths, a.Path)
		}
	}
	sort.Strings(cpPaths)

	javaBin := FindJavaTool("java")
	baseArgs := []string{
		"-Xmx4g",
		"-XX:+UseParallelGC",
		"--sun-misc-unsafe-memory-access=allow",
		"-Dsmie.compiler.cp=" + strings.Join(cpPaths, string(os.PathListSeparator)),
	}
	if p.jobs > 0 {
		baseArgs = append(baseArgs, "-Dsmie.jobs="+strconv.Itoa(p.jobs))
	}

	if os.Getenv("SMIE_NO_DAEMON") != "1" {
		sockPath := SocketPath(p.kotlinVersion)
		if conn, ok := connectOrStartSocketWorker(javaBin, baseArgs, workerDir, sockPath); ok {
			p.conn = conn
			p.stdin = conn
			go p.readLoop(conn)
			return nil
		}
	}

	args := append(append([]string{}, baseArgs...), "-cp", workerDir, "SmieWorker")
	cmd := exec.Command(javaBin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		p.err = err
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		p.err = err
		return err
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		p.err = fmt.Errorf("start SmieWorker: %w", err)
		return p.err
	}

	p.cmd = cmd
	p.stdin = stdin
	go p.readLoop(stdout)
	return nil
}

func SocketPath(kotlinVer string) string {
	h := sha256.Sum256([]byte(maven.SmieHome() + ":" + kotlinVer + ":" + workerCodeHash()))
	return fmt.Sprintf("/tmp/smie-%d-%s.sock", os.Getuid(), hex.EncodeToString(h[:6]))
}

func StopSocketWorker(kotlinVer string) {
	sock := SocketPath(kotlinVer)
	if conn, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
		_, _ = conn.Write([]byte("{\"op\":\"kill\"}\n"))
		_ = conn.Close()
	}
	_ = os.Remove(sock)
}

func connectOrStartSocketWorker(javaBin string, baseArgs []string, workerDir, sockPath string) (net.Conn, bool) {
	if conn, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond); err == nil {
		return conn, true
	}

	lockPath := sockPath + ".lock"
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX)
		defer func() {
			_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
			lf.Close()
		}()
		// Re-check after acquiring lock
		if conn, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond); err == nil {
			return conn, true
		}
	}

	args := append([]string{}, baseArgs...)
	args = append(args, "-Dsmie.socket="+sockPath, "-cp", workerDir, "SmieWorker")
	cmd := exec.Command(javaBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if devNull != nil {
		cmd.Stdin = devNull
		cmd.Stdout = devNull
		cmd.Stderr = devNull
	}
	if err := cmd.Start(); err != nil {
		if devNull != nil {
			devNull.Close()
		}
		return nil, false
	}
	if devNull != nil {
		devNull.Close()
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.DialTimeout("unix", sockPath, 100*time.Millisecond); err == nil {
			return conn, true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil, false
}

func (p *Pool) readLoop(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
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
		ch <- Response{ID: id, OK: false, Error: "SmieWorker exited unexpectedly"}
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
		if !resp.OK && resp.Error == "SmieWorker exited unexpectedly" && attempt == 0 && isSocket {
			p.resetConnection()
			continue
		}
		return resp, nil
	}
	return Response{}, fmt.Errorf("SmieWorker connection failed after retry")
}

// QuerySocketStatus queries the live status JSON of a running shared SmieWorker (without starting one).
func QuerySocketStatus(kotlinVer string) (map[string]any, string, bool) {
	sock := SocketPath(kotlinVer)
	conn, err := net.DialTimeout("unix", sock, 200*time.Millisecond)
	if err != nil {
		return nil, sock, false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Write([]byte("{\"id\":\"st\",\"op\":\"status\"}\n"))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return nil, sock, false
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil || !resp.OK {
		return nil, sock, false
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(resp.Error), &info); err != nil {
		return nil, sock, false
	}
	return info, sock, true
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
	})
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

func workerCodeHash() string {
	h := sha256.New()
	h.Write([]byte(smieWorkerJava))
	h.Write([]byte{0})
	h.Write([]byte(smieBytecodeToolsJava))
	h.Write([]byte{0})
	h.Write([]byte(smieCallGraphVerifierJava))
	h.Write([]byte{0})
	h.Write([]byte(smieThimChecksJava))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func ensureWorkerCompiled() (string, error) {
	ver := workerCodeHash()
	dir := filepath.Join(maven.SmieHome(), "worker", ver)
	classFile := filepath.Join(dir, "SmieWorker.class")
	toolsFile := filepath.Join(dir, "SmieBytecodeTools.class")
	cgFile := filepath.Join(dir, "SmieCallGraphVerifier.class")
	thimFile := filepath.Join(dir, "SmieThimChecks.class")
	if _, err := os.Stat(classFile); err == nil {
		if _, err2 := os.Stat(toolsFile); err2 == nil {
			if _, err3 := os.Stat(cgFile); err3 == nil {
				if _, err4 := os.Stat(thimFile); err4 == nil {
					return dir, nil
				}
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	src1 := filepath.Join(dir, "SmieWorker.java")
	src2 := filepath.Join(dir, "SmieBytecodeTools.java")
	src3 := filepath.Join(dir, "SmieCallGraphVerifier.java")
	src4 := filepath.Join(dir, "SmieThimChecks.java")
	if err := os.WriteFile(src1, []byte(smieWorkerJava), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(src2, []byte(smieBytecodeToolsJava), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(src3, []byte(smieCallGraphVerifierJava), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(src4, []byte(smieThimChecksJava), 0o644); err != nil {
		return "", err
	}
	javac := FindJavaTool("javac")
	cmd := exec.Command(javac, "--release", "27", "-d", dir, src1, src2, src3, src4)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("compile SmieWorker (JDK 27 required): %w\n%s", err, string(out))
	}
	return dir, nil
}

func FindJavaTool(name string) string {
	if jh := os.Getenv("JAVA_HOME"); jh != "" {
		cand := filepath.Join(jh, "bin", name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return name
}

func FindJavaHome() string {
	if jh := os.Getenv("JAVA_HOME"); jh != "" {
		return jh
	}
	javaPath, err := exec.LookPath("java")
	if err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(javaPath)
	if err == nil {
		javaPath = resolved
	}
	return filepath.Dir(filepath.Dir(javaPath))
}

// PackageJar packs classesDir, resourceDirs (honoring exclusions), and extraDirs into an uncompressed deterministic JAR.
func PackageJar(outJar, classesDir string, resourceDirs []string, resourceExcludes []string, extraResourceDirs []string, mainClass string) error {
	if err := os.MkdirAll(filepath.Dir(outJar), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", outJar, time.Now().UnixNano())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)

	seen := make(map[string]bool)
	fixedTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	manifest := "Manifest-Version: 1.0\nCreated-By: smie\nEnable-Native-Access: ALL-UNNAMED\n"
	if mainClass != "" {
		manifest += "Main-Class: " + mainClass + "\n"
	}
	seen["META-INF/MANIFEST.MF"] = true
	hdr := &zip.FileHeader{
		Name:     "META-INF/MANIFEST.MF",
		Method:   zip.Store,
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

	addTree := func(root string, checkExcludes bool) error {
		if root == "" {
			return nil
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			return nil
		}
		var files []string
		err = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			files = append(files, p)
			return nil
		})
		if err != nil {
			return err
		}
		sort.Strings(files)
		for _, p := range files {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			zipName := filepath.ToSlash(rel)
			if checkExcludes && isExcluded(zipName) {
				continue
			}
			if seen[zipName] {
				continue
			}
			seen[zipName] = true
			fh := &zip.FileHeader{
				Name:     zipName,
				Method:   zip.Store,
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

	if err := addTree(classesDir, false); err != nil {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	for _, rd := range extraResourceDirs {
		if err := addTree(rd, false); err != nil {
			zw.Close()
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	for _, rd := range resourceDirs {
		if err := addTree(rd, true); err != nil {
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
