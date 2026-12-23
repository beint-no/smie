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

type Diagnostic struct {
	Severity string `json:"severity"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Message  string `json:"message"`
}

type CompileRequest struct {
	ID         string   `json:"id"`
	KtFiles    []string `json:"kt_files"`
	JavaFiles  []string `json:"java_files"`
	Classpath  []string `json:"classpath"`
	KotlinArgs []string `json:"kotlin_args"`
	JavacArgs  []string `json:"javac_args"`
	OutDir     string   `json:"out_dir"`
	JVMTarget  string   `json:"jvm_target"`
	ModuleName string   `json:"module_name"`
}

type CompileResponse struct {
	ID          string       `json:"id"`
	OK          bool         `json:"ok"`
	Error       string       `json:"error,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// Pool manages an ephemeral build-scoped JVM worker process.
// It starts lazily only when the first Compile call is made, and shuts down cleanly on Close().
type Pool struct {
	kotlinVersion string
	repos         []string
	jobs          int

	mu      sync.Mutex
	started bool
	cmd     *exec.Cmd
	conn    net.Conn
	stdin   io.WriteCloser
	pending map[string]chan CompileResponse
	seq     atomic.Int64
	err     error
}

func NewPool(kotlinVersion string, repos []string, jobs int) *Pool {
	return &Pool{
		kotlinVersion: kotlinVersion,
		repos:         repos,
		jobs:          jobs,
		pending:       make(map[string]chan CompileResponse),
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

	// Resolve kotlin-compiler-embeddable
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

	javaBin := findJavaTool("java")
	baseArgs := []string{
		"-Xmx1536m",
		"-XX:+UseParallelGC",
		"-XX:TieredStopAtLevel=1",
	}
	if supportsUnsafeAllow(javaBin) {
		baseArgs = append(baseArgs, "--sun-misc-unsafe-memory-access=allow")
	}
	baseArgs = append(baseArgs, "-Dsmie.compiler.cp="+strings.Join(cpPaths, string(os.PathListSeparator)))
	if p.jobs > 0 {
		baseArgs = append(baseArgs, "-Dsmie.jobs="+strconv.Itoa(p.jobs))
	}

	// Try shared stateless Unix-socket worker unless SMIE_NO_DAEMON=1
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
	h := sha256.Sum256([]byte(maven.SmieHome() + ":" + kotlinVer))
	return fmt.Sprintf("/tmp/smie-%d-%s.sock", os.Getuid(), hex.EncodeToString(h[:6]))
}

func connectOrStartSocketWorker(javaBin string, baseArgs []string, workerDir, sockPath string) (net.Conn, bool) {
	if conn, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond); err == nil {
		return conn, true
	}

	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, false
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
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var resp CompileResponse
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
	// If stdout closes unexpectedly, unblock any waiting callers
	p.mu.Lock()
	for id, ch := range p.pending {
		ch <- CompileResponse{ID: id, OK: false, Error: "SmieWorker exited unexpectedly"}
		delete(p.pending, id)
	}
	p.mu.Unlock()
}

func (p *Pool) Compile(req CompileRequest) (CompileResponse, error) {
	if err := p.ensureStarted(); err != nil {
		return CompileResponse{}, err
	}
	id := strconv.FormatInt(p.seq.Add(1), 10)
	req.ID = id
	data, err := json.Marshal(req)
	if err != nil {
		return CompileResponse{}, err
	}
	ch := make(chan CompileResponse, 1)

	p.mu.Lock()
	p.pending[id] = ch
	_, writeErr := p.stdin.Write(append(data, '\n'))
	if writeErr != nil {
		delete(p.pending, id)
		p.mu.Unlock()
		return CompileResponse{}, writeErr
	}
	p.mu.Unlock()

	resp := <-ch
	return resp, nil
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

func ensureWorkerCompiled() (string, error) {
	h := sha256.Sum256([]byte(smieWorkerJava))
	ver := hex.EncodeToString(h[:8])
	dir := filepath.Join(maven.SmieHome(), "worker", ver)
	classFile := filepath.Join(dir, "SmieWorker.class")
	if _, err := os.Stat(classFile); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	srcFile := filepath.Join(dir, "SmieWorker.java")
	if err := os.WriteFile(srcFile, []byte(smieWorkerJava), 0o644); err != nil {
		return "", err
	}
	javac := findJavaTool("javac")
	cmd := exec.Command(javac, "-d", dir, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("compile SmieWorker.java: %w\n%s", err, string(out))
	}
	return dir, nil
}

func findJavaTool(name string) string {
	if jh := os.Getenv("JAVA_HOME"); jh != "" {
		cand := filepath.Join(jh, "bin", name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return name
}

var (
	unsafeCheckOnce sync.Once
	unsafeSupported bool
)

func supportsUnsafeAllow(javaBin string) bool {
	unsafeCheckOnce.Do(func() {
		cmd := exec.Command(javaBin, "--sun-misc-unsafe-memory-access=allow", "-version")
		unsafeSupported = cmd.Run() == nil
	})
	return unsafeSupported
}

// PackageJar packs classesDir and any resourceDirs into a deterministic JAR at outJar.
func PackageJar(outJar, classesDir string, resourceDirs []string, mainClass string) error {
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

	// Write MANIFEST.MF
	manifest := "Manifest-Version: 1.0\nCreated-By: smie\n"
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

	addTree := func(root string) error {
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

	if err := addTree(classesDir); err != nil {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	for _, rd := range resourceDirs {
		if err := addTree(rd); err != nil {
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
