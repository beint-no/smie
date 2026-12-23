package pgcluster

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

	// Coordinate initialization/start across parallel worktrees with flock
	lockPath := filepath.Join(baseDir, "cluster.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Info{}, err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return Info{}, err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	dataDir := filepath.Join(baseDir, "data")
	infoPath := filepath.Join(baseDir, "info.json")
	pgCtl := filepath.Join(binDir, "pg_ctl")

	// Check if already running and reachable
	if data, err := os.ReadFile(infoPath); err == nil {
		var info Info
		if json.Unmarshal(data, &info) == nil && info.Port > 0 && info.Version == ver {
			if isPortOpen(info.Port) {
				return info, nil
			}
		}
	}

	// Initialize cluster once if needed
	var password string
	if data, err := os.ReadFile(infoPath); err == nil {
		var old Info
		if json.Unmarshal(data, &old) == nil && old.Password != "" {
			password = old.Password
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "PG_VERSION")); err != nil {
		_ = os.RemoveAll(dataDir)
		_ = os.RemoveAll(filepath.Join(baseDir, "migrated"))
		password = randomHex(16)
		pwFile := filepath.Join(baseDir, "pw.tmp")
		if err := os.WriteFile(pwFile, []byte(password), 0o600); err != nil {
			return Info{}, err
		}
		initdb := filepath.Join(binDir, "initdb")
		cmd := exec.Command(initdb,
			"-D", dataDir,
			"--username=vev",
			"--auth=scram-sha-256",
			"--pwfile="+pwFile,
			"--encoding=UTF8",
			"--locale=C",
		)
		out, err := cmd.CombinedOutput()
		_ = os.Remove(pwFile)
		if err != nil {
			return Info{}, fmt.Errorf("initdb failed: %w\n%s", err, string(out))
		}
	}
	if password == "" {
		// Stale dataDir without info.json — reinitialize cleanly
		_ = os.RemoveAll(dataDir)
		_ = os.RemoveAll(filepath.Join(baseDir, "migrated"))
		return Info{}, fmt.Errorf("corrupt pg19 state; rerun to reinitialize")
	}

	port, err := pickFreePort()
	if err != nil {
		return Info{}, err
	}
	logFile := filepath.Join(baseDir, "postgres.log")
	pgOpts := fmt.Sprintf(
		"-h 127.0.0.1 -p %d -c unix_socket_directories='' -c max_connections=200 "+
			"-c shared_buffers=256MB -c fsync=off -c full_page_writes=off -c synchronous_commit=off "+
			"-c statement_timeout=120000 -c lock_timeout=30000 -c idle_in_transaction_session_timeout=600000",
		port,
	)
	cmd := exec.Command(pgCtl, "-D", dataDir, "-l", logFile, "-o", pgOpts, "-w", "start")
	if out, err := cmd.CombinedOutput(); err != nil {
		return Info{}, fmt.Errorf("pg_ctl start failed: %w\n%s", err, string(out))
	}

	info := Info{
		Port:     port,
		User:     "vev",
		Password: password,
		Version:  ver,
		BinDir:   binDir,
	}
	raw, _ := json.MarshalIndent(info, "", "  ")
	_ = os.WriteFile(infoPath, raw, 0o600)
	return info, nil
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
	if _, err := os.Stat(marker); err == nil {
		return info, nil
	}

	lockPath := filepath.Join(migDir, dbName+".lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Info{}, err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return Info{}, err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	// Double-check after acquiring lock
	if _, err := os.Stat(marker); err == nil {
		return info, nil
	}

	if err := migrateFn(info); err != nil {
		return Info{}, err
	}
	_ = os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)), 0o644)
	return info, nil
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
