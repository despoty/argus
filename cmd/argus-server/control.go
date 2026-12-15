package main

// Local control socket: lets root on the panel host reach the agents' terminal
// channel from the command line (argus-server servers / exec / shell).
//
// It is a unix socket inside the data directory (mode 0600, data dir 0700), so
// only the service user and root can connect; it is never exposed on the
// network. The same three switches as the web terminal apply (install flag,
// per-server switch, global switch), and every session is audited.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"

	"argus/internal/proto"
)

const controlActor = "local-root"

func controlPath(dataDir string) string { return filepath.Join(dataDir, "ctl.sock") }

func (app *App) serveControl(path string) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		log.Printf("control socket: %v", err)
		return
	}
	_ = os.Chmod(path, 0o600)
	log.Printf("control socket on %s", path)
	srv := &http.Server{Handler: app.controlMux(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
}

// controlMux serves the local socket and, on an HA leader, /ha/v1/ctl/ for
// authenticated cluster members (so `argus exec` works from any member).
func (app *App) controlMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/servers", app.ctlServers)
	mux.HandleFunc("GET /v1/term", app.ctlTerm)
	return mux
}

type ctlServer struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Online   bool   `json:"online"`
	Terminal bool   `json:"terminal"` // all three switches on and online
	Reason   string `json:"reason,omitempty"`
	OS       string `json:"os,omitempty"`
	Country  string `json:"country,omitempty"`
	AgentVer string `json:"agent_ver,omitempty"`
}

func (app *App) termReady(id string) (conn *agentConn, name string, reason string) {
	var global, per, found bool
	app.store.View(func(d *Data) {
		global = d.Settings.TerminalEnabled
		if sv := d.server(id); sv != nil {
			found, per, name = true, sv.TerminalEnabled, sv.Name
		}
	})
	app.rt.mu.RLock()
	agentTerm := false
	if l := app.rt.srv[id]; l != nil {
		conn, agentTerm = l.conn, l.AgentTerm
	}
	app.rt.mu.RUnlock()
	switch {
	case !found:
		return nil, "", "no such server"
	case !global:
		return nil, name, "web terminal is off in global settings"
	case !per:
		return nil, name, "terminal switch is off for this server"
	case conn == nil:
		return nil, name, "agent offline"
	case !agentTerm:
		return nil, name, "agent was installed without --terminal"
	}
	return conn, name, ""
}

func (app *App) ctlServers(w http.ResponseWriter, r *http.Request) {
	var cfgs []ServerCfg
	app.store.View(func(d *Data) {
		for _, s := range d.Servers {
			cfgs = append(cfgs, *s)
		}
	})
	out := []ctlServer{}
	for _, s := range cfgs {
		c := ctlServer{ID: s.ID, Name: s.Name, Country: s.CountryCode}
		app.rt.mu.RLock()
		if l := app.rt.srv[s.ID]; l != nil {
			c.Online, c.OS, c.AgentVer = l.Online && l.conn != nil, l.Host.OS, l.AgentVer
		}
		app.rt.mu.RUnlock()
		conn, _, reason := app.termReady(s.ID)
		c.Terminal, c.Reason = conn != nil, reason
		out = append(out, c)
	}
	writeJSON(w, 200, out)
}

// GET /v1/term?server=ID -> websocket relayed to a root PTY on the agent.
func (app *App) ctlTerm(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("server")
	purpose := clip(r.URL.Query().Get("purpose"), 120)
	conn, name, reason := app.termReady(id)
	if conn == nil {
		writeErr(w, 409, reason)
		return
	}
	h := app.hub
	sid := randHex(16)
	tw := &termWait{serverID: id, login: controlActor, ch: make(chan *pairConn, 1), gone: make(chan struct{}), expires: time.Now().Add(30 * time.Second)}
	defer close(tw.gone)
	h.mu.Lock()
	h.terms["agent:"+sid] = tw
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.terms, "agent:"+sid); h.mu.Unlock() }()

	detail := name
	if purpose != "" {
		detail += " · " + purpose
	}
	actor := controlActor
	if via := r.Header.Get("X-Argus-Via"); via != "" {
		actor = "root@" + clip(via, 40)
	}
	app.store.Audit("local", actor, "terminal.cli", detail)
	var notify bool
	app.store.View(func(d *Data) { notify = d.Alerts.NotifyTerm })
	if notify && !strings.HasPrefix(purpose, "exec") { // exec batches would spam; they are audited
		app.alerts.notify("", fmt.Sprintf("🖥 本机 root 通过命令行打开了 <b>%s</b> 的终端", esc(name)), 0)
	}

	// local socket only: no browser, so no Origin check is needed
	cc, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer cc.CloseNow()
	cc.SetReadLimit(proto.MaxTermFrame)
	conn.push(proto.Msg{T: "term_open", SID: sid})
	var pc *pairConn
	select {
	case pc = <-tw.ch:
	case <-time.After(20 * time.Second):
		cc.Close(4001, "agent did not respond")
		return
	case <-r.Context().Done():
		return
	}
	defer close(pc.done)
	defer pc.c.CloseNow()
	relay(cc, pc.c)
}

// ---------------- client side ----------------

var ctlCached *http.Client

// ctlClient talks to the local control socket when a panel runs here, and
// otherwise (HA cluster member) to the current leader over the HA API.
func ctlClient(dataDir string) *http.Client {
	if ctlCached != nil {
		return ctlCached
	}
	sock := controlPath(dataDir)
	if c, err := net.DialTimeout("unix", sock, time.Second); err == nil {
		c.Close()
		ctlCached = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
		return ctlCached
	}
	if cfg, err := loadHAConfig(); err == nil && cfg != nil {
		n := newHANode(cfg, "")
		if leader := n.findLeader(); leader != "" {
			ctlCached = &http.Client{Transport: &haCtlTransport{base: cfg.Peers[leader], secret: cfg.Secret, node: cfg.Node}}
			return ctlCached
		}
	}
	ctlCached = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	return ctlCached
}

type haCtlTransport struct{ base, secret, node string }

func (t *haCtlTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	u, err := url.Parse(t.base + "/ha/v1/ctl" + r.URL.Path)
	if err != nil {
		return nil, err
	}
	u.RawQuery = r.URL.RawQuery
	r2 := r.Clone(r.Context())
	r2.URL, r2.Host = u, u.Host
	r2.Header.Set("Authorization", "Bearer "+t.secret)
	r2.Header.Set("X-Argus-Node", t.node)
	return http.DefaultTransport.RoundTrip(r2)
}

func ctlListServers(dataDir string) ([]ctlServer, error) {
	resp, err := ctlClient(dataDir).Get("http://argus/v1/servers")
	if err != nil {
		return nil, fmt.Errorf("cannot reach argus-server on %s (is it running, and are you root?): %w", controlPath(dataDir), err)
	}
	defer resp.Body.Close()
	var out []ctlServer
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// ctlPick resolves "all", an id, an exact name or a unique case-insensitive substring.
func ctlPick(list []ctlServer, sel string) ([]ctlServer, error) {
	if sel == "all" {
		var out []ctlServer
		for _, s := range list {
			if s.Terminal {
				out = append(out, s)
			}
		}
		return out, nil
	}
	var out []ctlServer
	for _, part := range strings.Split(sel, ",") {
		part = strings.TrimSpace(part)
		var hit []ctlServer
		for _, s := range list {
			if s.ID == part || strings.EqualFold(s.Name, part) {
				hit = []ctlServer{s}
				break
			}
			if strings.Contains(strings.ToLower(s.Name), strings.ToLower(part)) {
				hit = append(hit, s)
			}
		}
		switch len(hit) {
		case 0:
			return nil, fmt.Errorf("no server matches %q", part)
		case 1:
			out = append(out, hit[0])
		default:
			names := []string{}
			for _, s := range hit {
				names = append(names, s.Name)
			}
			return nil, fmt.Errorf("%q matches several servers: %s", part, strings.Join(names, ", "))
		}
	}
	return out, nil
}

func ctlDial(ctx context.Context, dataDir, serverID, purpose string) (*websocket.Conn, error) {
	u := "ws://argus/v1/term?server=" + serverID + "&purpose=" + strings.ReplaceAll(purpose, " ", "+")
	c, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: ctlClient(dataDir)})
	if err != nil {
		if resp != nil && resp.Body != nil {
			var e struct {
				Error string `json:"error"`
			}
			if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error != "" {
				return nil, errors.New(e.Error)
			}
		}
		return nil, err
	}
	c.SetReadLimit(proto.MaxTermFrame)
	return c, nil
}
