package worker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/beint-no/smie/internal/maven"
)

// The heap has to hold compilers for every worktree that builds at the same time.
const workerHeap = "6g"

func runDir() string { return filepath.Join(maven.SmieHome(), "run") }

// socketPath returns where a worker listens. Unix socket paths are limited to about 100 bytes, so a long SMIE_HOME
// gets a private directory under /tmp instead.
func socketPath(id string) (string, error) {
	dir := runDir()
	if len(dir) > 75 {
		dir = shortRunDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("%s is not a directory owned by the current user", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, id+".sock"), nil
}

func dial(sock string) (net.Conn, error) { return net.DialTimeout("unix", sock, time.Second) }

func connectOrStart(jdk JDK, args []string, code, sock string) (net.Conn, error) {
	if conn, err := dial(sock); err == nil {
		return conn, nil
	}
	unlock, err := maven.LockFile(sock + ".lock")
	if err != nil {
		return nil, err
	}
	defer unlock()
	if conn, err := dial(sock); err == nil {
		return conn, nil
	}

	logPath := strings.TrimSuffix(sock, ".sock") + ".log"
	log, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	args = append(append([]string{}, args...), "-Dsmie.socket="+sock, "-cp", code, "SmieWorker")
	cmd := exec.Command(jdk.Tool("java"), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir = filepath.Dir(sock) // not the worktree that happened to start it, which may be deleted
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the compiler worker: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timeout := time.After(60 * time.Second)
	for {
		if conn, err := dial(sock); err == nil {
			return conn, nil
		}
		select {
		case err := <-exited:
			out, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("the compiler worker did not start (%v):\n%s", err, out)
		case <-timeout:
			_ = cmd.Process.Kill()
			return nil, fmt.Errorf("the compiler worker did not start within 60 s, see %s", logPath)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Status describes a running worker.
type Status struct {
	Socket     string `json:"socket"`
	PID        int    `json:"pid"`
	UptimeMs   int64  `json:"uptime_ms"`
	Requests   int64  `json:"requests"`
	Active     int    `json:"active"`
	HeapUsedMB int64  `json:"heap_used_mb"`
	HeapMaxMB  int64  `json:"heap_max_mb"`
}

// Running returns every worker started from this SMIE_HOME.
func Running() []Status {
	var out []Status
	for _, dir := range []string{runDir(), shortRunDir()} {
		socks, _ := filepath.Glob(filepath.Join(dir, "*.sock"))
		for _, sock := range socks {
			if st, err := queryStatus(sock); err == nil {
				out = append(out, st)
			}
		}
	}
	return out
}

func queryStatus(sock string) (Status, error) {
	conn, err := dial(sock)
	if err != nil {
		return Status{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("{\"op\":\"status\"}\n")); err != nil {
		return Status{}, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return Status{}, err
	}
	st := Status{Socket: sock}
	return st, json.Unmarshal(line, &st)
}

// StopAll stops every worker of this SMIE_HOME and returns how many there were.
func StopAll() int {
	running := Running()
	for _, st := range running {
		if conn, err := dial(st.Socket); err == nil {
			_, _ = conn.Write([]byte("{\"op\":\"kill\"}\n"))
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _ = conn.Read(make([]byte, 1)) // returns when the process is gone
			_ = conn.Close()
		}
	}
	return len(running)
}
