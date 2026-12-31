//go:build unix

package ipc

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// tryLock takes an exclusive lock that lasts until f is closed or the process
// ends. It returns false if another process holds it.
func tryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// startDetached starts bin so that it outlives the editor.
func startDetached(bin, dir string, log *os.File) (*exec.Cmd, error) {
	cmd := exec.Command(bin)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, cmd.Start()
}
