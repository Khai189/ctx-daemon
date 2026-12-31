//go:build unix

// Package ipc connects shims to the single per-user daemon.
package ipc

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Khai189/ctx-daemon/internal/api"
)

// ErrRunning means another daemon already holds the lock.
var ErrRunning = errors.New("ctx-daemon is already running")

const (
	// Change this whenever api changes incompatibly, so that a new shim starts a
	// new daemon instead of talking to an old one that is still running.
	protocol = "v1"

	startTimeout = 5 * time.Second
	callTimeout  = 30 * time.Second
)

// StateDir returns the private directory for the socket, database and log.
func StateDir() (string, error) {
	dir := os.Getenv("CTX_STATE_DIR")
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(cache, "ctx-daemon")
	}
	dir = filepath.Join(dir, protocol)
	return dir, os.MkdirAll(dir, 0o700)
}

func socketPath(dir string) string { return filepath.Join(dir, "daemon.sock") }

// Listen takes the single-daemon lock and binds the socket. The lock is held
// until the process exits, so a stale socket file can be removed safely.
func Listen(dir string) (net.Listener, error) {
	lock, err := os.OpenFile(filepath.Join(dir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrRunning
		}
		return nil, err
	}
	if err := os.Remove(socketPath(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return nil, err
	}
	// Record the PID so that the daemon can be found and stopped.
	if err := errors.Join(lock.Truncate(0), writePID(lock)); err != nil {
		lock.Close()
		return nil, err
	}
	ln, err := net.Listen("unix", socketPath(dir))
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &lockedListener{ln, lock}, nil
}

func writePID(f *os.File) error {
	_, err := fmt.Fprintln(f, os.Getpid())
	return err
}

// lockedListener keeps the lock file reachable; otherwise the garbage collector
// would close it and release the lock.
type lockedListener struct {
	net.Listener
	lock *os.File
}

func (l *lockedListener) Close() error {
	return errors.Join(l.Listener.Close(), l.lock.Close())
}

// Call sends one request, starting the daemon first if it is not running.
func Call(req api.Request) (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	conn, err := net.Dial("unix", socketPath(dir))
	if err != nil {
		if conn, err = startAndDial(dir); err != nil {
			return "", err
		}
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(callTimeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return "", fmt.Errorf("send to ctx-daemon: %w", err)
	}
	var resp api.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return "", fmt.Errorf("read from ctx-daemon: %w", err)
	}
	if resp.Error != "" {
		return "", errors.New(resp.Error)
	}
	return resp.Text, nil
}

func startAndDial(dir string) (net.Conn, error) {
	bin, err := daemonBinary()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(dir, "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlive the editor
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ctx-daemon: %w", err)
	}
	go cmd.Wait() // reap it if it loses the lock race and exits

	for deadline := time.Now().Add(startTimeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if conn, err := net.Dial("unix", socketPath(dir)); err == nil {
			return conn, nil
		}
	}
	return nil, fmt.Errorf("ctx-daemon did not start; see %s", logPath)
}

// daemonBinary prefers the copy installed beside this executable, because
// editors launched from the desktop often lack ~/go/bin on PATH.
func daemonBinary() (string, error) {
	if self, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(self), "ctx-daemon")
		if _, err := os.Stat(sibling); err == nil {
			return sibling, nil
		}
	}
	return exec.LookPath("ctx-daemon")
}
