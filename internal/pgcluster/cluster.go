package pgcluster

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/beint-no/smie/internal/maven"
)

var (
	pgBinOnce sync.Once
	pgBinDir  string
	pgBinVer  string
	pgBinErr  error
)

type Info struct {
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Version  string `json:"version"`
	BinDir   string `json:"bin_dir"`
}

func (i Info) MaintenanceURL() string {
	return fmt.Sprintf("jdbc:postgresql://127.0.0.1:%d/postgres", i.Port)
}

func (i Info) DatabaseURL(db string) string {
	return fmt.Sprintf("jdbc:postgresql://127.0.0.1:%d/%s", i.Port, db)
}

// FindPostgres19Bin locates PostgreSQL 19 binaries (memoized per process).
func FindPostgres19Bin() (string, string, error) {
	pgBinOnce.Do(func() {
		pgBinDir, pgBinVer, pgBinErr = findPostgres19BinUncached()
	})
	return pgBinDir, pgBinVer, pgBinErr
}

func findPostgres19BinUncached() (string, string, error) {
	candidates := []string{}
	if env := os.Getenv("POSTGRES_BIN"); env != "" {
		candidates = append(candidates, env)
	}
	candidates = append(candidates,
		"/opt/homebrew/opt/postgresql@19/bin",
		"/usr/local/opt/postgresql@19/bin",
		"/opt/homebrew/bin",
		"/usr/lib/postgresql/19/bin",
		"",
	)
	for _, dir := range candidates {
		pg := "postgres"
		if dir != "" {
			pg = filepath.Join(dir, "postgres")
		}
		out, err := exec.Command(pg, "--version").Output()
		if err != nil {
			continue
		}
		ver := strings.TrimSpace(string(out))
		if strings.Contains(ver, "PostgreSQL) 19.") {
			if dir == "" {
				if p, err := exec.LookPath("postgres"); err == nil {
					dir = filepath.Dir(p)
				}
			}
			return dir, ver, nil
		}
	}
	return "", "", fmt.Errorf("PostgreSQL 19 binaries not found (set POSTGRES_BIN or install postgresql@19)")
}

// EnsureRunning starts or reuses the shared persistent PostgreSQL 19 cluster in ~/.smie/pg19.
func EnsureRunning() (Info, error) {
	binDir, ver, err := FindPostgres19Bin()
	if err != nil {
		return Info{}, err
	}

	baseDir := filepath.Join(maven.SmieHome(), "pg19")
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return Info{}, err
	}

	unlock, err := maven.LockFile(filepath.Join(baseDir, "cluster.lock"))
	if err != nil {
		return Info{}, err
	}
	defer unlock()

	dataDir := filepath.Join(baseDir, "data")
	infoPath := filepath.Join(baseDir, "info.json")
	pgCtl := filepath.Join(binDir, "pg_ctl")

	var info Info
	if data, err := os.ReadFile(infoPath); err == nil {
		_ = json.Unmarshal(data, &info)
	}
	if info.Password != "" && info.Version == ver && serving(dataDir, info.Port) {
		return info, nil
	}

	// The cluster runs without fsync, so it is only trusted after a clean shutdown. Otherwise it is made again, which
	// takes seconds: it holds nothing but migrated copies of schemas.
	password := info.Password
	if password == "" || !shutDownCleanly(binDir, dataDir) {
		_ = exec.Command(pgCtl, "-D", dataDir, "-m", "immediate", "-w", "stop").Run()
		if err := errors.Join(os.RemoveAll(dataDir), os.RemoveAll(filepath.Join(baseDir, "migrated")), os.Remove(infoPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Info{}, err
		}
		password = randomHex(16)
		pwFile := filepath.Join(baseDir, "pw.tmp")
		if err := os.WriteFile(pwFile, []byte(password), 0o600); err != nil {
			return Info{}, err
		}
		out, err := exec.Command(filepath.Join(binDir, "initdb"), "-D", dataDir, "--username=vev", "--auth=scram-sha-256",
			"--pwfile="+pwFile, "--encoding=UTF8", "--locale=C", "--no-sync").CombinedOutput()
		_ = os.Remove(pwFile)
		if err != nil {
			return Info{}, fmt.Errorf("initdb failed: %w\n%s", err, out)
		}
	}

	port, err := pickFreePort()
	if err != nil {
		return Info{}, err
	}
	logFile := filepath.Join(baseDir, "postgres.log")
	pgOpts := fmt.Sprintf(
		"-h 127.0.0.1 -p %d -c unix_socket_directories='' -c max_connections=200 "+
			"-c dynamic_shared_memory_type=mmap "+ // systemd may empty /dev/shm when another session of the user ends
			"-c shared_buffers=256MB -c fsync=off -c full_page_writes=off -c synchronous_commit=off "+
			"-c statement_timeout=120000 -c lock_timeout=30000 -c idle_in_transaction_session_timeout=600000",
		port,
	)
	cmd := exec.Command(pgCtl, "-D", dataDir, "-l", logFile, "-o", pgOpts, "-w", "start")
	if out, err := cmd.CombinedOutput(); err != nil {
		return Info{}, fmt.Errorf("pg_ctl start failed: %w\n%s", err, string(out))
	}

	info = Info{
		Port:     port,
		User:     "vev",
		Password: password,
		Version:  ver,
		BinDir:   binDir,
	}
	raw, _ := json.MarshalIndent(info, "", "  ")
	if err := os.WriteFile(infoPath, raw, 0o600); err != nil {
		return Info{}, err
	}
	return info, nil
}

// serving reports whether the postmaster of this data directory is alive and listens on port. A port check alone could
// find some other program.
func serving(dataDir string, port int) bool {
	data, err := os.ReadFile(filepath.Join(dataDir, "postmaster.pid"))
	if err != nil {
		return false
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 4 || strings.TrimSpace(lines[3]) != strconv.Itoa(port) {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	return err == nil && syscall.Kill(pid, 0) == nil && isPortOpen(port)
}

func shutDownCleanly(binDir, dataDir string) bool {
	cmd := exec.Command(filepath.Join(binDir, "pg_controldata"), "-D", dataDir)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(out)) {
		if k, v, ok := strings.Cut(line, ":"); ok && k == "Database cluster state" {
			return strings.TrimSpace(v) == "shut down"
		}
	}
	return false
}

// CreateDatabase creates an empty database.
func CreateDatabase(info Info, name string) error {
	cmd := exec.Command(filepath.Join(info.BinDir, "createdb"), "-h", "127.0.0.1", "-p", strconv.Itoa(info.Port), "-U", info.User,
		"--maintenance-db=postgres", name)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+info.Password)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create database %s: %w: %s", name, err, out)
	}
	return nil
}

// DropDatabase removes a database. Failing to is harmless: it only takes up space.
func DropDatabase(info Info, name string) {
	cmd := exec.Command(filepath.Join(info.BinDir, "dropdb"), "-h", "127.0.0.1", "-p", strconv.Itoa(info.Port), "-U", info.User,
		"--maintenance-db=postgres", "--if-exists", "--force", name)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+info.Password)
	_ = cmd.Run()
}

// Migrated schemas nobody has used for this long are dropped.
const keepDatabase = 7 * 24 * time.Hour

func dropUnused(info Info, migDir string) {
	markers, _ := filepath.Glob(filepath.Join(migDir, "*.ok"))
	for _, marker := range markers {
		st, err := os.Stat(marker)
		if err != nil || time.Since(st.ModTime()) < keepDatabase {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(marker), ".ok")
		unlock, ok, err := maven.TryLockFile(filepath.Join(migDir, name+".lock"))
		if err != nil || !ok {
			continue
		}
		if os.Remove(marker) == nil {
			DropDatabase(info, name)
		}
		unlock()
	}
}

// Stop stops the shared PostgreSQL 19 cluster if running.
func Stop() error {
	baseDir := filepath.Join(maven.SmieHome(), "pg19")
	dataDir := filepath.Join(baseDir, "data")
	binDir, _, err := FindPostgres19Bin()
	if err != nil {
		return err
	}
	pgCtl := filepath.Join(binDir, "pg_ctl")
	cmd := exec.Command(pgCtl, "-D", dataDir, "-m", "fast", "stop")
	_ = cmd.Run()
	return nil
}

// WithMigratedDatabase coordinates a one-time migration of `dbName` across processes/worktrees.
// If `dbName` was already migrated in this persistent cluster, `migrateFn` is skipped completely!
func WithMigratedDatabase(dbName string, migrateFn func(Info) error) (Info, error) {
	info, err := EnsureRunning()
	if err != nil {
		return Info{}, err
	}

	migDir := filepath.Join(maven.SmieHome(), "pg19", "migrated")
	if err := os.MkdirAll(migDir, 0o755); err != nil {
		return Info{}, err
	}
	marker := filepath.Join(migDir, dbName+".ok")
	if used(marker) {
		return info, nil
	}

	unlock, err := maven.LockFile(filepath.Join(migDir, dbName+".lock"))
	if err != nil {
		return Info{}, err
	}
	defer unlock()

	// Double-check after acquiring lock
	if used(marker) {
		return info, nil
	}

	if err := migrateFn(info); err != nil {
		return Info{}, err
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return Info{}, err
	}
	dropUnused(info, migDir)
	return info, nil
}

// used reports whether a database is ready, and records that it is still in use.
func used(marker string) bool {
	now := time.Now()
	return os.Chtimes(marker, now, now) == nil
}

func isPortOpen(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 150*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func pickFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
