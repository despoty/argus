// argus-agent: lightweight monitoring agent. It only makes outbound connections to the
// argus server (wss), never listens on any port, and executes nothing except an
// interactive shell when terminal access was explicitly allowed at install time.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"argus/internal/proto"

	"github.com/coder/websocket"
)

const defaultConfig = "/etc/argus/agent.json"

type Config struct {
	Server        string `json:"server"` // https://srv.example.com
	ID            string `json:"id"`
	Secret        string `json:"secret"`
	AllowTerminal bool   `json:"allow_terminal"`
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("argus-agent ")
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "enroll":
		enrollCmd(os.Args[2:])
	case "run":
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		cfgPath := fs.String("config", defaultConfig, "config file")
		_ = fs.Parse(os.Args[2:])
		cfg, err := loadConfig(*cfgPath)
		if err != nil {
			log.Fatalf("load config: %v", err)
		}
		run(cfg)
	case "version":
		fmt.Println(proto.Version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: argus-agent enroll --server URL --token TOKEN [--terminal] [--config PATH]\n       argus-agent run [--config PATH]\n       argus-agent version")
	os.Exit(2)
}

func loadConfig(p string) (*Config, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	u, err := url.Parse(c.Server)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("server must be an https:// URL")
	}
	if c.ID == "" || c.Secret == "" {
		return nil, errors.New("missing id/secret; run enroll first")
	}
	return &c, nil
}

// enrollCmd exchanges a one-time enrollment token for a permanent agent credential.
func enrollCmd(args []string) {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	server := fs.String("server", "", "server URL, e.g. https://srv.example.com")
	token := fs.String("token", "", "one-time enrollment token")
	term := fs.Bool("terminal", false, "allow the web terminal (agent must run as root)")
	cfgPath := fs.String("config", defaultConfig, "config file to write")
	_ = fs.Parse(args)
	u, err := url.Parse(*server)
	if err != nil || u.Scheme != "https" || u.Host == "" || *token == "" {
		log.Fatal("--server https://... and --token are required")
	}
	body, _ := json.Marshal(map[string]string{"token": *token})
	cl := &http.Client{Timeout: 20 * time.Second}
	resp, err := cl.Post(strings.TrimRight(*server, "/")+"/api/agent/enroll", "application/json", bytes.NewReader(body))
	if err != nil {
		log.Fatalf("enroll: %v", err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		log.Fatalf("enroll failed: %s %s", resp.Status, strings.TrimSpace(string(rb)))
	}
	var r struct{ ID, Secret string }
	if err := json.Unmarshal(rb, &r); err != nil || r.ID == "" || r.Secret == "" {
		log.Fatalf("bad enroll response")
	}
	cfg := Config{Server: strings.TrimRight(*server, "/"), ID: r.ID, Secret: r.Secret, AllowTerminal: *term}
	out, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.MkdirAll(filepath.Dir(*cfgPath), 0o755); err != nil {
		log.Fatal(err)
	}
	tmp := *cfgPath + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		log.Fatal(err)
	}
	if err := os.Rename(tmp, *cfgPath); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("enrolled as %s (terminal %v), config written to %s\n", r.ID, *term, *cfgPath)
}

// ---------------------------------------------------------------------------

type agent struct {
	cfg  *Config
	send chan proto.Msg

	mu        sync.Mutex
	pingStop  context.CancelFunc
	httpStop  context.CancelFunc
	termCount int
}

func run(cfg *Config) {
	a := &agent{cfg: cfg}
	backoff := time.Second
	for {
		start := time.Now()
		err := a.session()
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		log.Printf("disconnected: %v; retrying in %s", err, backoff)
		time.Sleep(backoff + jitter(backoff/2))
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(max)))
	return time.Duration(n.Int64())
}

func (a *agent) wsURL(path string) string {
	u, _ := url.Parse(a.cfg.Server)
	u.Scheme = "wss"
	u.Path = path
	return u.String()
}

func (a *agent) authHeader() http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+a.cfg.ID+"."+a.cfg.Secret)
	h.Set("User-Agent", "argus-agent/"+proto.Version)
	return h
}

func (a *agent) session() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
	c, resp, err := websocket.Dial(dctx, a.wsURL("/api/agent/ws"), &websocket.DialOptions{HTTPHeader: a.authHeader()})
	dcancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("unauthorized (agent removed or secret wrong): %w", err)
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(proto.MaxControlFrame)
	log.Printf("connected to %s", a.cfg.Server)

	a.send = make(chan proto.Msg, 64)
	defer a.stopTasks()

	errc := make(chan error, 3)
	// writer
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-a.send:
				b, _ := json.Marshal(m)
				wctx, wc := context.WithTimeout(ctx, 15*time.Second)
				err := c.Write(wctx, websocket.MessageText, b)
				wc()
				if err != nil {
					errc <- err
					return
				}
			}
		}
	}()
	// keepalive
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pc := context.WithTimeout(ctx, 15*time.Second)
				err := c.Ping(pctx)
				pc()
				if err != nil {
					errc <- fmt.Errorf("ping: %w", err)
					return
				}
			}
		}
	}()

	host := collectHost()
	a.push(proto.Msg{T: "hello", Ver: proto.Version, Terminal: a.cfg.AllowTerminal, Host: &host})

	// state reporter
	go func() {
		col := newCollector()
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		n := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				st := col.collect()
				a.push(proto.Msg{T: "state", State: &st})
				n++
				if n%200 == 0 { // refresh static host info every ~10 min
					h := collectHost()
					a.push(proto.Msg{T: "hello", Ver: proto.Version, Terminal: a.cfg.AllowTerminal, Host: &h})
				}
			}
		}
	}()

	// reader
	go func() {
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				errc <- err
				return
			}
			var m proto.Msg
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			a.handle(ctx, m)
		}
	}()
	return <-errc
}

func (a *agent) push(m proto.Msg) {
	select {
	case a.send <- m:
	default: // drop when the link is congested rather than blocking collectors
	}
}

func (a *agent) stopTasks() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pingStop != nil {
		a.pingStop()
		a.pingStop = nil
	}
	if a.httpStop != nil {
		a.httpStop()
		a.httpStop = nil
	}
}

func (a *agent) handle(ctx context.Context, m proto.Msg) {
	switch m.T {
	case "config":
		a.mu.Lock()
		if a.pingStop != nil {
			a.pingStop()
		}
		if a.httpStop != nil {
			a.httpStop()
		}
		pctx, pc := context.WithCancel(ctx)
		hctx, hc := context.WithCancel(ctx)
		a.pingStop, a.httpStop = pc, hc
		a.mu.Unlock()
		targets := m.PingTargets
		if len(targets) > proto.MaxPingTargets {
			targets = targets[:proto.MaxPingTargets]
		}
		checks := m.HTTPChecks
		if len(checks) > proto.MaxHTTPChecks {
			checks = checks[:proto.MaxHTTPChecks]
		}
		go a.pingLoop(pctx, targets, m.PingInterval)
		for _, hc := range checks {
			go a.httpLoop(hctx, hc)
		}
	case "term_open":
		if !a.cfg.AllowTerminal {
			log.Printf("refused terminal request: terminal not allowed by local config")
			return
		}
		if !validSID(m.SID) {
			return
		}
		a.mu.Lock()
		if a.termCount >= 3 {
			a.mu.Unlock()
			log.Printf("refused terminal: too many sessions")
			return
		}
		a.termCount++
		a.mu.Unlock()
		go func() {
			defer func() { a.mu.Lock(); a.termCount--; a.mu.Unlock() }()
			if err := a.terminal(m.SID); err != nil {
				log.Printf("terminal %s: %v", m.SID[:8], err)
			}
		}()
	}
}

func validSID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}
