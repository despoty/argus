package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"argus/internal/proto"

	"github.com/coder/websocket"
)

type agentConn struct {
	id   string
	c    *websocket.Conn
	send chan []byte
	stop context.CancelFunc
}

func (ac *agentConn) push(m proto.Msg) {
	b, _ := json.Marshal(m)
	select {
	case ac.send <- b:
	default:
	}
}

// pending terminal session: browser side waits for the agent to dial back.
type termWait struct {
	serverID string
	login    string
	ch       chan *pairConn
	gone     chan struct{} // closed when the browser side has gone away
	expires  time.Time
}

type Hub struct {
	app   *App
	mu    sync.Mutex
	terms map[string]*termWait
}

func newHub(app *App) *Hub { return &Hub{app: app, terms: map[string]*termWait{}} }

// authAgent validates "Authorization: Bearer <id>.<secret>".
func (h *Hub) authAgent(r *http.Request) (string, bool) {
	v := r.Header.Get("Authorization")
	if !strings.HasPrefix(v, "Bearer ") {
		return "", false
	}
	id, secret, ok := strings.Cut(strings.TrimPrefix(v, "Bearer "), ".")
	if !ok || !validID(id) || len(secret) != 64 {
		return "", false
	}
	var hash string
	h.app.store.View(func(d *Data) {
		if s := d.server(id); s != nil {
			hash = s.SecretHash
		}
	})
	if hash == "" || !eqConst(sha256Hex(secret), hash) {
		return "", false
	}
	return id, true
}

// POST /api/agent/enroll {token} -> {id, secret}
func (h *Hub) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !readJSON(w, r, 1<<10, &req) {
		return
	}
	th := sha256Hex(strings.TrimSpace(req.Token))
	secret := randHex(32)
	var sid string
	err := h.app.store.Update(func(d *Data) error {
		now := time.Now()
		keep := d.Enrollments[:0]
		for _, e := range d.Enrollments {
			if now.After(e.Expires) {
				continue
			}
			if sid == "" && eqConst(e.TokenHash, th) {
				sid = e.ServerID // consume: single use
				continue
			}
			keep = append(keep, e)
		}
		d.Enrollments = keep
		if sid == "" {
			return fmt.Errorf("invalid token")
		}
		s := d.server(sid)
		if s == nil {
			return fmt.Errorf("server gone")
		}
		s.SecretHash = sha256Hex(secret)
		return nil
	})
	if err != nil {
		h.app.store.Audit(clientIP(r), "agent", "enroll.denied", "")
		writeErr(w, http.StatusForbidden, "invalid or expired token")
		return
	}
	// a re-enroll rotates the secret: drop any connection still using the old one
	h.app.rt.mu.Lock()
	if l := h.app.rt.srv[sid]; l != nil && l.conn != nil {
		l.conn.stop()
	}
	h.app.rt.mu.Unlock()
	h.app.store.Audit(clientIP(r), "agent", "enroll.ok", sid)
	writeJSON(w, 200, map[string]string{"id": sid, "secret": secret})
}

func (h *Hub) agentConfig() proto.Msg {
	m := proto.Msg{T: "config"}
	h.app.store.View(func(d *Data) {
		m.PingInterval = d.Settings.PingIntervalS
		for _, t := range d.PingTargets {
			m.PingTargets = append(m.PingTargets, proto.PingTarget{ID: t.ID, Host: t.Host, Port: t.Port})
		}
	})
	return m
}

// configFor builds the per-server config (ping targets + the website checks assigned to it).
func (h *Hub) configFor(id string) proto.Msg {
	m := h.agentConfig()
	h.app.store.View(func(d *Data) {
		for _, s := range d.Sites {
			if !s.Enabled {
				continue
			}
			assigned := len(s.Probes) == 0
			for _, p := range s.Probes {
				if p == id {
					assigned = true
				}
			}
			if assigned {
				m.HTTPChecks = append(m.HTTPChecks, proto.HTTPCheck{ID: s.ID, URL: s.URL, Method: s.Method, TimeoutS: s.TimeoutS,
					ExpectMin: s.ExpectMin, ExpectMax: s.ExpectMax, Keyword: s.Keyword, IntervalS: s.IntervalS})
			}
		}
	})
	return m
}

// pushConfigAll re-sends configuration to every connected agent (after admin changes).
func (h *Hub) pushConfigAll() {
	h.app.rt.mu.RLock()
	var conns []*agentConn
	for _, l := range h.app.rt.srv {
		if l.conn != nil {
			conns = append(conns, l.conn)
		}
	}
	h.app.rt.mu.RUnlock()
	for _, c := range conns {
		c.push(h.configFor(c.id))
	}
}

func (h *Hub) handleAgentWS(w http.ResponseWriter, r *http.Request) {
	id, ok := h.authAgent(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{})
	if err != nil {
		return
	}
	c.SetReadLimit(proto.MaxControlFrame)
	ctx, cancel := context.WithCancel(context.Background())
	ac := &agentConn{id: id, c: c, send: make(chan []byte, 32), stop: cancel}
	ip := clientIP(r)

	rt := h.app.rt
	rt.mu.Lock()
	l := rt.live(id)
	if l.conn != nil {
		l.conn.stop() // newest connection wins
	}
	l.conn = ac
	wasOnline := l.Online
	l.Online, l.LastSeen, l.IP = true, time.Now(), ip
	if !wasOnline {
		l.Since = time.Now()
	}
	rt.mu.Unlock()
	log.Printf("agent %s connected from %s", id, ip)
	go h.app.locate(id, ip)
	h.app.alerts.serverOnline(id, wasOnline)

	defer func() {
		cancel()
		c.CloseNow()
		rt.mu.Lock()
		if l.conn == ac {
			l.conn = nil
		}
		rt.mu.Unlock()
	}()

	ac.push(h.configFor(id))
	go func() { // writer + keepalive
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-ac.send:
				wc, cc := context.WithTimeout(ctx, 15*time.Second)
				err := c.Write(wc, websocket.MessageText, b)
				cc()
				if err != nil {
					cancel()
					return
				}
			case <-t.C:
				pc, cc := context.WithTimeout(ctx, 15*time.Second)
				err := c.Ping(pc)
				cc()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	msgLimiter := newTokenCounter(120) // max 120 messages per minute per agent
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		if !msgLimiter.ok() {
			continue
		}
		var m proto.Msg
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		h.onAgentMsg(id, m)
	}
}

func (h *Hub) onAgentMsg(id string, m proto.Msg) {
	var period trafficPeriod
	if m.T == "state" {
		now := time.Now()
		day := 1
		h.app.store.View(func(d *Data) {
			if s := d.server(id); s != nil {
				day = resetDay(s, now)
			}
		})
		period = periodFor(day, now)
	}
	var known map[string]bool
	if m.T == "http" {
		known = map[string]bool{}
		h.app.store.View(func(d *Data) {
			for _, s := range d.Sites {
				known[s.ID] = true
			}
		})
	}
	rt := h.app.rt
	rt.mu.Lock()
	defer rt.mu.Unlock()
	l := rt.live(id)
	l.LastSeen = time.Now()
	switch m.T {
	case "hello":
		if m.Host != nil {
			hi := *m.Host
			hi.Hostname, hi.CPUModel = clip(hi.Hostname, 64), clip(hi.CPUModel, 96)
			hi.OS, hi.OSVersion, hi.Kernel, hi.Arch, hi.Virtualization = clip(hi.OS, 32), clip(hi.OSVersion, 32), clip(hi.Kernel, 64), clip(hi.Arch, 16), clip(hi.Virtualization, 32)
			if len(hi.Mounts) > 16 {
				hi.Mounts = hi.Mounts[:16]
			}
			hi.IPv4, hi.IPv6 = "", ""
			l.Host = hi
		}
		l.AgentVer, l.AgentTerm = clip(m.Ver, 16), m.Terminal
	case "state":
		if m.State != nil {
			l.addState(*m.State)
			l.addTraffic(*m.State, period, time.Now())
		}
	case "ping":
		if len(m.Ping) <= proto.MaxPingTargets {
			l.addPing(m.Ping)
		}
	case "http":
		for _, r := range m.HTTP {
			if !known[r.ID] {
				continue
			}
			r.Err = clip(r.Err, 120)
			r.At = time.Now().Unix()
			s := rt.site(r.ID)
			if len(s.Results) < 256 {
				s.Results[id] = r
			}
		}
	}
}

// ---------------- terminal relay ----------------

// POST /api/admin/servers/{id}/terminal -> {sid}
func (h *Hub) handleTermCreate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s, _ := h.app.auth.current(r)
	var global, per bool
	var name string
	h.app.store.View(func(d *Data) {
		global = d.Settings.TerminalEnabled
		if sv := d.server(id); sv != nil {
			per, name = sv.TerminalEnabled, sv.Name
		}
	})
	h.app.rt.mu.RLock()
	l := h.app.rt.srv[id]
	var conn *agentConn
	agentTerm := false
	if l != nil {
		conn, agentTerm = l.conn, l.AgentTerm
	}
	h.app.rt.mu.RUnlock()
	switch {
	case !global:
		writeErr(w, 403, "网页终端已在全局设置中关闭")
		return
	case !per:
		writeErr(w, 403, "该机器的网页终端开关未开启")
		return
	case conn == nil:
		writeErr(w, 409, "agent 不在线")
		return
	case !agentTerm:
		writeErr(w, 403, "该机器安装 agent 时未允许终端（需用 --terminal 重新安装）")
		return
	}
	sid := randHex(16)
	h.mu.Lock()
	n := 0
	for k, t := range h.terms {
		if time.Now().Before(t.expires) {
			n++
		} else {
			delete(h.terms, k)
		}
	}
	if n > 20 {
		h.mu.Unlock()
		writeErr(w, 429, "too many pending sessions")
		return
	}
	h.terms[sid] = &termWait{serverID: id, login: s.Login, ch: make(chan *pairConn, 1), gone: make(chan struct{}), expires: time.Now().Add(30 * time.Second)}
	h.mu.Unlock()
	h.app.store.Audit(clientIP(r), s.Login, "terminal.open", name)
	var notify bool
	h.app.store.View(func(d *Data) { notify = d.Alerts.NotifyTerm })
	if notify {
		h.app.alerts.notify("", fmt.Sprintf("🖥 管理员 <b>%s</b> 打开了 <b>%s</b> 的网页终端（IP %s）", esc(s.Login), esc(name), esc(clientIP(r))), 0)
	}
	writeJSON(w, 200, map[string]string{"sid": sid})
}

// GET /api/admin/term?sid= (browser websocket)
func (h *Hub) handleTermBrowser(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("sid")
	s, _ := h.app.auth.current(r)
	if s == nil || len(sid) != 32 {
		writeErr(w, 401, "unauthorized")
		return
	}
	h.mu.Lock()
	tw := h.terms[sid]
	if tw != nil && tw.login == s.Login {
		delete(h.terms, sid) // browser side may attach only once
	} else {
		tw = nil
	}
	h.mu.Unlock()
	if tw == nil || time.Now().After(tw.expires) {
		writeErr(w, 404, "no such session")
		return
	}
	// websocket.Accept enforces Origin == Host (cross-site websocket hijacking protection)
	defer close(tw.gone)
	bc, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer bc.CloseNow()
	bc.SetReadLimit(proto.MaxTermFrame)

	h.app.rt.mu.RLock()
	var conn *agentConn
	if l := h.app.rt.srv[tw.serverID]; l != nil {
		conn = l.conn
	}
	h.app.rt.mu.RUnlock()
	if conn == nil {
		bc.Close(4000, "agent offline")
		return
	}
	// register the pairing slot for the agent side, then ask the agent to dial back
	h.mu.Lock()
	h.terms["agent:"+sid] = tw
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.terms, "agent:"+sid); h.mu.Unlock() }()
	conn.push(proto.Msg{T: "term_open", SID: sid})

	var pc *pairConn
	select {
	case pc = <-tw.ch:
	case <-time.After(20 * time.Second):
		bc.Close(4001, "agent did not respond")
		return
	case <-r.Context().Done():
		return
	}
	defer close(pc.done)
	defer pc.c.CloseNow()
	relay(bc, pc.c)
}

// GET /api/agent/term?sid= (agent websocket)
func (h *Hub) handleTermAgent(w http.ResponseWriter, r *http.Request) {
	id, ok := h.authAgent(r)
	if !ok {
		writeErr(w, 401, "unauthorized")
		return
	}
	sid := r.URL.Query().Get("sid")
	h.mu.Lock()
	tw := h.terms["agent:"+sid]
	if tw != nil {
		delete(h.terms, "agent:"+sid)
	}
	h.mu.Unlock()
	if tw == nil || tw.serverID != id {
		writeErr(w, 404, "no such session")
		return
	}
	ac, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ac.SetReadLimit(proto.MaxTermFrame)
	pc := &pairConn{c: ac, done: make(chan struct{})}
	defer ac.CloseNow()
	select {
	case tw.ch <- pc:
		select { // keep the handler alive until the relay has finished
		case <-pc.done:
		case <-tw.gone:
		}
	case <-tw.gone:
	}
}

type pairConn struct {
	c    *websocket.Conn
	done chan struct{}
}

// relay copies frames in both directions until either side closes.
func relay(a, b *websocket.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cp := func(dst, src *websocket.Conn) {
		defer cancel()
		for {
			typ, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			wc, cc := context.WithTimeout(ctx, 20*time.Second)
			err = dst.Write(wc, typ, data)
			cc()
			if err != nil {
				return
			}
		}
	}
	go cp(a, b)
	cp(b, a)
	a.Close(websocket.StatusNormalClosure, "")
	b.Close(websocket.StatusNormalClosure, "")
}

// simple per-connection message counter (fixed window)
type tokenCounter struct {
	max   int
	n     int
	reset time.Time
}

func newTokenCounter(perMin int) *tokenCounter {
	return &tokenCounter{max: perMin, reset: time.Now().Add(time.Minute)}
}
func (t *tokenCounter) ok() bool {
	if time.Now().After(t.reset) {
		t.n, t.reset = 0, time.Now().Add(time.Minute)
	}
	t.n++
	return t.n <= t.max
}
