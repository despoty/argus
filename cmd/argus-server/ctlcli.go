package main

// Command-line access to the agents' root terminal through the local control
// socket (see control.go):
//
//	argus-server servers
//	argus-server exec [--timeout 10m] <server|a,b|all> 'command ...'
//	argus-server shell <server>

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

func cliServers(dataDir string) {
	list, err := ctlListServers(dataDir)
	if err != nil {
		fatalf("%v", err)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	fmt.Printf("%-12s  %-36s  %-7s  %-8s  %s\n", "ID", "NAME", "ONLINE", "TERMINAL", "OS")
	for _, s := range list {
		term := "yes"
		if !s.Terminal {
			term = "no (" + s.Reason + ")"
		}
		fmt.Printf("%-12s  %-36s  %-7v  %-8s  %s\n", s.ID, s.Name, s.Online, term, s.OS)
	}
}

type execResult struct {
	srv  ctlServer
	out  string
	code int
	err  error
	took time.Duration
}

func cliExec(dataDir, sel, command string, timeout time.Duration) {
	list, err := ctlListServers(dataDir)
	if err != nil {
		fatalf("%v", err)
	}
	targets, err := ctlPick(list, sel)
	if err != nil {
		fatalf("%v", err)
	}
	if len(targets) == 0 {
		fatalf("no server with a usable terminal (see: argus-server servers)")
	}
	results := make([]execResult, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)
	for i, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			start := time.Now()
			out, code, err := runRemote(dataDir, t, command, timeout)
			results[i] = execResult{srv: t, out: out, code: code, err: err, took: time.Since(start)}
		}()
	}
	wg.Wait()
	failed := 0
	for _, r := range results {
		if len(results) > 1 {
			status := fmt.Sprintf("exit %d", r.code)
			if r.err != nil {
				status = "error: " + r.err.Error()
			}
			fmt.Printf("===== %s [%s, %.1fs] =====\n", r.srv.Name, status, r.took.Seconds())
		} else if r.err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", r.srv.Name, r.err)
		}
		fmt.Print(r.out)
		if r.out != "" && !strings.HasSuffix(r.out, "\n") {
			fmt.Println()
		}
		if r.err != nil || r.code != 0 {
			failed++
		}
	}
	if len(results) == 1 {
		if results[0].err != nil {
			os.Exit(255)
		}
		os.Exit(results[0].code)
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "%d of %d servers failed\n", failed, len(results))
		os.Exit(1)
	}
}

// runRemote drives a root PTY on the agent: it turns echo off, runs the
// command non-interactively between markers and reads back output + exit code.
// Markers are printed with printf so that their full text never appears in the
// echoed input.
func runRemote(dataDir string, t ctlServer, command string, timeout time.Duration) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := ctlDial(ctx, dataDir, t.ID, "exec")
	if err != nil {
		return "", -1, err
	}
	defer c.CloseNow()
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"t":"resize","cols":250,"rows":50}`))

	tag := randHex(6)
	var mu sync.Mutex
	var buf bytes.Buffer
	changed := make(chan struct{}, 1)
	readErr := make(chan error, 1)
	go func() {
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			mu.Lock()
			buf.Write(b)
			mu.Unlock()
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}()
	waitFor := func(re *regexp.Regexp) ([]int, error) {
		for {
			mu.Lock()
			loc := re.FindSubmatchIndex(buf.Bytes())
			mu.Unlock()
			if loc != nil {
				return loc, nil
			}
			select {
			case <-changed:
			case err := <-readErr:
				return nil, fmt.Errorf("terminal closed: %v", err)
			case <-ctx.Done():
				return nil, fmt.Errorf("timed out after %s", timeout)
			}
		}
	}
	send := func(s string) error { return c.Write(ctx, websocket.MessageBinary, []byte(s)) }

	if err := send(fmt.Sprintf("stty -echo -onlcr 2>/dev/null; unset HISTFILE; export TERM=dumb PAGER=cat SYSTEMD_PAGER=cat SYSTEMD_COLORS=0; printf '__ARG%%s__\\n' 'US_READY_%s'\n", tag)); err != nil {
		return "", -1, err
	}
	ready := regexp.MustCompile(`__ARGUS_READY_` + tag + `__\r?\n`)
	loc, err := waitFor(ready)
	if err != nil {
		return "", -1, err
	}
	mu.Lock()
	buf.Next(loc[1]) // drop banner, prompt and setup noise
	mu.Unlock()

	// the command travels base64-encoded in <=1000 byte lines (a PTY line is capped at 4 KiB)
	b64 := base64.StdEncoding.EncodeToString([]byte(command))
	v := "__argus_" + tag
	if err := send(v + "=''\n"); err != nil {
		return "", -1, err
	}
	for len(b64) > 0 {
		n := min(1000, len(b64))
		if err := send(fmt.Sprintf("%s=\"$%s\"'%s'\n", v, v, b64[:n])); err != nil {
			return "", -1, err
		}
		b64 = b64[n:]
	}
	line := fmt.Sprintf(`printf '__ARG%%s__\n' 'US_BEGIN_%[1]s'; "${BASH:-sh}" -c "$(printf %%s "$%[2]s" | base64 -d)" </dev/null 2>&1; printf '\n__ARG%%s_%%s__\n' 'US_END_%[1]s' "$?"; exit`+"\n", tag, v)
	if err := send(line); err != nil {
		return "", -1, err
	}
	end := regexp.MustCompile(`(?s)__ARGUS_BEGIN_` + tag + `__\r?\n(.*?)\r?\n__ARGUS_END_` + tag + `_(\d+)__`)
	loc, err = waitFor(end)
	mu.Lock()
	all := buf.Bytes()
	mu.Unlock()
	if err != nil {
		// return whatever was produced after the begin marker
		if i := bytes.Index(all, []byte("__ARGUS_BEGIN_"+tag+"__")); i >= 0 {
			return strings.ReplaceAll(string(all[i+len("__ARGUS_BEGIN_"+tag+"__\n"):]), "\r\n", "\n"), -1, err
		}
		return "", -1, err
	}
	out := strings.ReplaceAll(string(all[loc[2]:loc[3]]), "\r\n", "\n")
	code, _ := strconv.Atoi(string(all[loc[4]:loc[5]]))
	c.Close(websocket.StatusNormalClosure, "")
	return out, code, nil
}

func cliShell(dataDir, sel string) {
	list, err := ctlListServers(dataDir)
	if err != nil {
		fatalf("%v", err)
	}
	targets, err := ctlPick(list, sel)
	if err != nil || len(targets) != 1 {
		if err == nil {
			err = fmt.Errorf("pick exactly one server")
		}
		fatalf("%v", err)
	}
	t := targets[0]
	if !t.Terminal {
		fatalf("%s: %s", t.Name, t.Reason)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := ctlDial(ctx, dataDir, t.ID, "shell")
	if err != nil {
		fatalf("%s: %v", t.Name, err)
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	stty := func(args ...string) string {
		cmd := exec.Command("stty", args...)
		cmd.Stdin = os.Stdin
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}
	saved := stty("-g")
	if saved != "" {
		stty("raw", "-echo")
		defer stty(saved)
	}
	if f := strings.Fields(stty("size")); len(f) == 2 {
		rows, _ := strconv.Atoi(f[0])
		cols, _ := strconv.Atoi(f[1])
		b, _ := json.Marshal(map[string]any{"t": "resize", "cols": cols, "rows": rows})
		_ = c.Write(ctx, websocket.MessageText, b)
	}
	fmt.Fprintf(os.Stderr, "connected to %s (exit the shell to close)\r\n", t.Name)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				if c.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					cancel()
					return
				}
			}
			if err != nil {
				cancel()
				return
			}
		}
	}()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			break
		}
		_, _ = os.Stdout.Write(b)
	}
	_, _ = io.WriteString(os.Stderr, "\r\nconnection closed\r\n")
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "argus-server: "+format+"\n", a...)
	os.Exit(2)
}
