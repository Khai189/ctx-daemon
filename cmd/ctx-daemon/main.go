// Command ctx-daemon is the per-user background process. ctx-mcp starts it on demand.
package main

import (
	"context"
	"errors"
	"log"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Khai189/ctx-daemon/internal/daemon"
	"github.com/Khai189/ctx-daemon/internal/ipc"
	"github.com/Khai189/ctx-daemon/internal/store"
)

const idleLimit = time.Hour

func main() {
	if err := run(); err != nil && !errors.Is(err, ipc.ErrRunning) {
		log.Fatal(err)
	}
}

func run() error {
	dir, err := ipc.StateDir()
	if err != nil {
		return err
	}
	ln, err := ipc.Listen(dir)
	if err != nil {
		return err
	}
	defer ln.Close()
	st, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, func() { ln.Close() })

	log.Printf("ctx-daemon serving from %s", dir)
	d := &daemon.Daemon{Store: st}
	go d.CloseWhenIdle(ln, idleLimit)
	return d.Serve(ln)
}
