package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"sync"
	"time"

	"argus/internal/proto"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

const termIdleTimeout = 30 * time.Minute

// terminal dials back to the server for a session id the server announced over the
// authenticated control channel and attaches a login shell to it.
func (a *agent) terminal(sid string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dctx, dc := context.WithTimeout(ctx, 20*time.Second)
	c, _, err := websocket.Dial(dctx, a.wsURL("/api/agent/term")+"?sid="+sid, &websocket.DialOptions{HTTPHeader: a.authHeader()})
	dc()
	if err != nil {
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(proto.MaxTermFrame)

	shell := "/bin/bash"
	if _, err := os.Stat(shell); err != nil {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell, "-l")
	home := "/root"
	if u, err := user.Current(); err == nil {
		home = u.HomeDir
	}
	cmd.Dir = home
	cmd.Env = []string{
		"TERM=xterm-256color", "HOME=" + home, "LANG=C.UTF-8",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 32})
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	var once sync.Once
	stop := func() { once.Do(cancel) }
	lastInput := time.Now()
	var mu sync.Mutex

	// pty -> ws
	go func() {
		defer stop()
		buf := make([]byte, 16<<10)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				wctx, wc := context.WithTimeout(ctx, 20*time.Second)
				werr := c.Write(wctx, websocket.MessageBinary, buf[:n])
				wc()
				if werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	// idle watchdog
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				mu.Lock()
				idle := time.Since(lastInput)
				mu.Unlock()
				if idle > termIdleTimeout {
					c.Close(websocket.StatusNormalClosure, "idle timeout")
					stop()
					return
				}
			}
		}
	}()
	// ws -> pty
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			stop()
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return nil
		}
		mu.Lock()
		lastInput = time.Now()
		mu.Unlock()
		if typ == websocket.MessageBinary {
			if _, err := f.Write(b); err != nil {
				return err
			}
			continue
		}
		var ctl proto.TermCtl
		if json.Unmarshal(b, &ctl) == nil && ctl.T == "resize" && ctl.Cols > 0 && ctl.Rows > 0 && ctl.Cols < 1000 && ctl.Rows < 500 {
			_ = pty.Setsize(f, &pty.Winsize{Cols: ctl.Cols, Rows: ctl.Rows})
		}
	}
}
