package main

// High availability: one active panel, warm standbys, automatic failover.
//
// Every member runs a small "voter". A panel node may serve the dashboard only
// while it holds a lease granted by a majority of voters; it renews the lease
// every haTick and exits (systemd restarts it as standby) as soon as it can no
// longer be sure of a majority. A voter grants a lease to a new node only after
// the previous holder's lease has expired on that voter, and refuses all grants
// for one lease period after it starts, so two leaders can never overlap.
//
// The leader pushes data.json on every change and the history snapshot every
// haSyncEvery to the other panel nodes; they accept pushes only from the node
// their own voter recognises as the lease holder. On promotion a node loads the
// replicated files, starts the dashboard, points the DNS record at itself and
// sends a Telegram notice. When a higher-priority panel node has been healthy
// and in sync for haHandover, a lower-priority leader hands the lease back.
//
// Configuration (all members, identical except ARGUS_HA_NODE):
//
//	ARGUS_HA_NODE=alpha
//	ARGUS_HA_PEERS=alpha=http://10.0.0.1:8651,beta=http://10.0.0.2:8651,w1=http://10.0.0.3:8651,w2=http://10.0.0.4:8651
//	ARGUS_HA_PANELS=alpha,beta          # panel nodes in priority order; the rest are witnesses
//	ARGUS_HA_LISTEN=10.0.0.1:8651       # voter/sync API, keep it on a private network (WireGuard, Tailscale...)
//	ARGUS_HA_SECRET=<long random string>
//	ARGUS_HA_DNS_TOKEN / ARGUS_HA_DNS_ZONE / ARGUS_HA_DNS_NAME / ARGUS_HA_PUBLIC_IPV4 / ARGUS_HA_PUBLIC_IPV6

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	haLease      = 15 * time.Second
	haTick       = 3 * time.Second
	haMargin     = 3 * time.Second // leader stops trusting its lease this long before it ends
	haPrioWait   = 10 * time.Second
	haSyncEvery  = 30 * time.Second
	haHandover   = 10 * time.Minute
	haExit       = func(code int) { os.Exit(code) }
	haHTTPClient = &http.Client{Timeout: 4 * time.Second}
)

type haConfig struct {
	Node   string
	Peers  map[string]string // name -> base URL of its HA API
	Order  []string          // all members, as configured
	Panels []string          // panel nodes, priority order
	Listen string
	Secret string
	DNS    dnsConfig
}

func (c *haConfig) isPanel(n string) bool {
	for _, p := range c.Panels {
		if p == n {
			return true
		}
	}
	return false
}

func (c *haConfig) prio(n string) int {
	for i, p := range c.Panels {
		if p == n {
			return i
		}
	}
	return len(c.Panels)
}

func (c *haConfig) quorum() int { return len(c.Order)/2 + 1 }

func loadHAConfig() (*haConfig, error) {
	node := env("ARGUS_HA_NODE", "")
	if node == "" {
		return nil, nil
	}
	c := &haConfig{Node: node, Peers: map[string]string{}, Listen: env("ARGUS_HA_LISTEN", ""), Secret: env("ARGUS_HA_SECRET", "")}
	for _, p := range strings.Split(env("ARGUS_HA_PEERS", ""), ",") {
		name, u, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || name == "" || !strings.HasPrefix(u, "http") {
			continue
		}
		c.Peers[name] = strings.TrimRight(u, "/")
		c.Order = append(c.Order, name)
	}
	for _, p := range strings.Split(env("ARGUS_HA_PANELS", ""), ",") {
		if p = strings.TrimSpace(p); p != "" {
			c.Panels = append(c.Panels, p)
		}
	}
	c.DNS = dnsConfig{Token: env("ARGUS_HA_DNS_TOKEN", ""), Zone: env("ARGUS_HA_DNS_ZONE", ""), Name: env("ARGUS_HA_DNS_NAME", ""),
		IPv4: env("ARGUS_HA_PUBLIC_IPV4", ""), IPv6: env("ARGUS_HA_PUBLIC_IPV6", "")}
	switch {
	case c.Peers[node] == "":
		return nil, fmt.Errorf("ARGUS_HA_PEERS must include this node (%s)", node)
	case len(c.Order) < 3:
		return nil, errors.New("HA needs at least 3 members (e.g. 2 panels + 1 witness)")
	case len(c.Panels) == 0:
		return nil, errors.New("ARGUS_HA_PANELS is empty")
	case len(c.Secret) < 24:
		return nil, errors.New("ARGUS_HA_SECRET must be at least 24 characters")
	case c.Listen == "":
		return nil, errors.New("ARGUS_HA_LISTEN is required")
	}
	for _, p := range c.Panels {
		if c.Peers[p] == "" {
			return nil, fmt.Errorf("panel node %s is not in ARGUS_HA_PEERS", p)
		}
	}
	return c, nil
}

// ---------------- voter ----------------

type voter struct {
	mu      sync.Mutex
	holder  string
	expires time.Time
	quiet   time.Time // no grants before this (restart safety)
	synced  time.Time // last replication received (panel nodes)
}

func newVoter() *voter { return &voter{quiet: time.Now().Add(haLease)} }

func (v *voter) grant(cand string, d time.Duration) (bool, string, time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	if now.Before(v.quiet) && v.holder != cand {
		return false, v.holder, v.quiet.Sub(now)
	}
	if v.holder == "" || v.holder == cand || !now.Before(v.expires) {
		v.holder, v.expires = cand, now.Add(d)
		return true, cand, d
	}
	return false, v.holder, v.expires.Sub(now)
}

func (v *voter) release(cand string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.holder == cand {
		v.expires = time.Now()
	}
}

// current returns the holder whose lease is still running ("" if none).
func (v *voter) current() (string, time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.holder != "" && time.Now().Before(v.expires) {
		return v.holder, time.Until(v.expires)
	}
	return "", 0
}

// ---------------- node ----------------

type haStatus struct {
	Node     string `json:"node"`
	Role     string `json:"role"` // leader | standby | witness
	Holder   string `json:"holder"`
	LeaseMs  int64  `json:"lease_ms"`
	SyncedMs int64  `json:"synced_ago_ms"` // -1: never
}

type haNode struct {
	cfg     *haConfig
	dataDir string
	v       *voter

	mu        sync.Mutex
	leader    bool
	validTill time.Time

	promote func() // start serving (leader)
	onLead  func() // after promotion: DNS, notices (async)
	push    chan struct{}

	ctl      atomic.Value   // http.Handler of the control API while leading
	exit     func(code int) // os.Exit; tests replace it
	stop     chan struct{}  // closes the control loop (tests)
	isolated atomic.Bool    // fault injection: drop all HA traffic in and out
}

func newHANode(cfg *haConfig, dataDir string) *haNode {
	return &haNode{cfg: cfg, dataDir: dataDir, v: newVoter(), push: make(chan struct{}, 1), exit: haExit, stop: make(chan struct{})}
}

func (n *haNode) isLeader() bool { n.mu.Lock(); defer n.mu.Unlock(); return n.leader }

func (n *haNode) auth(r *http.Request) bool {
	return eqConst(r.Header.Get("Authorization"), "Bearer "+n.cfg.Secret)
}

func (n *haNode) role() string {
	switch {
	case !n.cfg.isPanel(n.cfg.Node):
		return "witness"
	case n.isLeader():
		return "leader"
	}
	return "standby"
}

func (n *haNode) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ha/v1/lease", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Node  string `json:"node"`
			DurMs int64  `json:"dur_ms"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&q) != nil || n.cfg.Peers[q.Node] == "" || !n.cfg.isPanel(q.Node) {
			writeErr(w, 400, "bad request")
			return
		}
		d := min(time.Duration(q.DurMs)*time.Millisecond, 2*haLease)
		ok, holder, left := n.v.grant(q.Node, d)
		writeJSON(w, 200, map[string]any{"granted": ok, "holder": holder, "left_ms": left.Milliseconds()})
	})
	mux.HandleFunc("POST /ha/v1/release", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Node string `json:"node"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&q) == nil {
			n.v.release(q.Node)
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /ha/v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, n.status())
	})
	mux.HandleFunc("PUT /ha/v1/sync/{file}", func(w http.ResponseWriter, r *http.Request) {
		file := map[string]string{"data": "data.json", "history": "history.json.gz"}[r.PathValue("file")]
		from := r.Header.Get("X-Argus-Node")
		holder, _ := n.v.current()
		switch {
		case file == "" || !n.cfg.isPanel(n.cfg.Node):
			writeErr(w, 404, "not found")
			return
		case n.isLeader():
			writeErr(w, 409, "this node is the leader")
			return
		case from == "" || from != holder:
			writeErr(w, 409, "sender does not hold the lease here")
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 256<<20))
		if err != nil {
			writeErr(w, 400, "read error")
			return
		}
		if file == "data.json" && !json.Valid(b) {
			writeErr(w, 400, "invalid json")
			return
		}
		if err := writeFileAtomic(filepath.Join(n.dataDir, file), b, 0o600); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		n.v.mu.Lock()
		n.v.synced = time.Now()
		n.v.mu.Unlock()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/ha/v1/ctl/", func(w http.ResponseWriter, r *http.Request) {
		h, _ := n.ctl.Load().(http.Handler)
		if h == nil || !n.isLeader() {
			writeErr(w, 409, "not the leader")
			return
		}
		r.Header.Set("X-Argus-Via", r.Header.Get("X-Argus-Node"))
		http.StripPrefix("/ha/v1/ctl", h).ServeHTTP(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.isolated.Load() {
			writeErr(w, 503, "isolated")
			return
		}
		if !n.auth(r) {
			writeErr(w, 401, "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (n *haNode) status() haStatus {
	h, left := n.v.current()
	n.v.mu.Lock()
	synced := int64(-1)
	if !n.v.synced.IsZero() {
		synced = time.Since(n.v.synced).Milliseconds()
	}
	n.v.mu.Unlock()
	return haStatus{Node: n.cfg.Node, Role: n.role(), Holder: h, LeaseMs: left.Milliseconds(), SyncedMs: synced}
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sync-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmp.Name(), mode)
	return os.Rename(tmp.Name(), path)
}

// call sends an authenticated request to a peer (or to the local voter directly).
func (n *haNode) call(ctx context.Context, peer, method, path string, body []byte, out any) error {
	if n.isolated.Load() {
		return errors.New("isolated")
	}
	req, err := http.NewRequestWithContext(ctx, method, n.cfg.Peers[peer]+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+n.cfg.Secret)
	req.Header.Set("X-Argus-Node", n.cfg.Node)
	resp, err := haHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: HTTP %d %s", peer, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// askAll asks every member for a lease; returns how many granted it.
func (n *haNode) askAll() int {
	body, _ := json.Marshal(map[string]any{"node": n.cfg.Node, "dur_ms": haLease.Milliseconds()})
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for _, p := range n.cfg.Order {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ok bool
			if p == n.cfg.Node {
				ok, _, _ = n.v.grant(n.cfg.Node, haLease)
			} else {
				var r struct {
					Granted bool `json:"granted"`
				}
				ctx, cancel := context.WithTimeout(context.Background(), haTick)
				defer cancel()
				ok = n.call(ctx, p, "POST", "/ha/v1/lease", body, &r) == nil && r.Granted
			}
			if ok {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return granted
}

func (n *haNode) releaseAll() {
	body, _ := json.Marshal(map[string]string{"node": n.cfg.Node})
	for _, p := range n.cfg.Order {
		if p == n.cfg.Node {
			n.v.release(n.cfg.Node)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = n.call(ctx, p, "POST", "/ha/v1/release", body, nil)
		cancel()
	}
}

// leaderVisible: does a majority currently see a running lease (held by anyone)?
func (n *haNode) leaderVisible() (bool, string) {
	seen, votes := 0, map[string]int{}
	for _, p := range n.cfg.Order {
		var st haStatus
		if p == n.cfg.Node {
			st = n.status()
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), haTick)
			err := n.call(ctx, p, "GET", "/ha/v1/status", nil, &st)
			cancel()
			if err != nil {
				continue
			}
		}
		if st.Holder != "" {
			seen++
			votes[st.Holder]++
		}
	}
	best, bn := "", 0
	for h, c := range votes {
		if c > bn {
			best, bn = h, c
		}
	}
	return seen > 0, best
}

// findLeader returns the node most members name as the lease holder.
func (n *haNode) findLeader() string {
	_, best := n.leaderVisible()
	return best
}

// cliHAStatus prints every member's view (argus-server ha).
func cliHAStatus() {
	cfg, err := loadHAConfig()
	if err != nil || cfg == nil {
		fatalf("ha: not configured here (%v)", err)
	}
	n := newHANode(cfg, "")
	fmt.Printf("%-10s %-8s %-10s %-9s %s\n", "NODE", "ROLE", "HOLDER", "LEASE", "LAST SYNC")
	for _, p := range cfg.Order {
		var st haStatus
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		err := n.call(ctx, p, "GET", "/ha/v1/status", nil, &st)
		cancel()
		if err != nil {
			fmt.Printf("%-10s %-8s %v\n", p, "DOWN", err)
			continue
		}
		sync := "-"
		if st.SyncedMs >= 0 {
			sync = (time.Duration(st.SyncedMs) * time.Millisecond).Round(time.Second).String() + " ago"
		}
		fmt.Printf("%-10s %-8s %-10s %-9s %s\n", p, st.Role, st.Holder, (time.Duration(st.LeaseMs) * time.Millisecond).Round(time.Second), sync)
	}
}

// run is the panel node's control loop; it never returns.
func (n *haNode) run() {
	t := time.NewTicker(haTick)
	defer t.Stop()
	var noLeaderSince, peerHealthySince time.Time
	for first := true; ; first = false {
		if !first {
			select {
			case <-t.C:
			case <-n.stop:
				return
			}
		}
		if n.isLeader() {
			start := time.Now()
			if n.askAll() >= n.cfg.quorum() {
				n.mu.Lock()
				n.validTill = start.Add(haLease - haMargin)
				n.mu.Unlock()
			}
			n.mu.Lock()
			lost := time.Now().After(n.validTill)
			n.mu.Unlock()
			if lost {
				log.Printf("ha: lost the majority lease; stepping down")
				n.exit(3)
				return
			}
			if n.handoverDue(&peerHealthySince) {
				log.Printf("ha: higher-priority node is healthy and in sync; handing over")
				n.pushNow(true)
				n.releaseAll()
				n.exit(0)
				return
			}
			continue
		}
		// standby: campaign only when nobody holds a lease, lower priority waits longer
		if seen, _ := n.leaderVisible(); seen {
			noLeaderSince = time.Time{}
			continue
		}
		if noLeaderSince.IsZero() {
			noLeaderSince = time.Now()
		}
		if time.Since(noLeaderSince) < time.Duration(n.cfg.prio(n.cfg.Node))*haPrioWait {
			continue
		}
		if _, err := os.Stat(filepath.Join(n.dataDir, "data.json")); err != nil {
			if time.Since(noLeaderSince) < haTick*2 {
				log.Printf("ha: no leader, but %s has no data yet (never synced); not campaigning", n.cfg.Node)
			}
			continue
		}
		start := time.Now()
		if g := n.askAll(); g >= n.cfg.quorum() {
			n.mu.Lock()
			n.leader, n.validTill = true, start.Add(haLease-haMargin)
			n.mu.Unlock()
			log.Printf("ha: %s won the lease (%d/%d votes); promoting", n.cfg.Node, g, len(n.cfg.Order))
			n.promote()
			if n.onLead != nil {
				go n.onLead()
			}
		} else {
			n.releaseAll() // do not block other candidates with partial grants
		}
	}
}

// handoverDue: a lower-priority leader returns the lease once a better panel node
// has been reachable and receiving replication for haHandover.
func (n *haNode) handoverDue(since *time.Time) bool {
	me := n.cfg.prio(n.cfg.Node)
	ok := false
	for _, p := range n.cfg.Panels[:me] {
		var st haStatus
		ctx, cancel := context.WithTimeout(context.Background(), haTick)
		err := n.call(ctx, p, "GET", "/ha/v1/status", nil, &st)
		cancel()
		if err == nil && st.Role == "standby" && st.SyncedMs >= 0 && st.SyncedMs < (2*haSyncEvery).Milliseconds() {
			ok = true
			break
		}
	}
	if !ok {
		*since = time.Time{}
		return false
	}
	if since.IsZero() {
		*since = time.Now()
	}
	return time.Since(*since) >= haHandover
}

// ---------------- replication (leader side) ----------------

func (n *haNode) replicate(app *App) {
	t := time.NewTicker(haSyncEvery)
	defer t.Stop()
	for {
		select {
		case <-n.push:
			n.pushFiles(app, false)
		case <-t.C:
			n.pushFiles(app, true)
		}
	}
}

func (n *haNode) pushNow(history bool) {
	if history {
		if a := haApp; a != nil {
			n.pushFiles(a, true)
		}
		return
	}
	select {
	case n.push <- struct{}{}:
	default:
	}
}

var haApp *App

func (n *haNode) pushFiles(app *App, history bool) {
	if !n.isLeader() {
		return
	}
	files := []string{"data"}
	if history {
		if err := app.rt.save(n.dataDir); err != nil {
			log.Printf("ha: save history: %v", err)
		}
		files = append(files, "history")
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(n.dataDir, map[string]string{"data": "data.json", "history": "history.json.gz"}[f]))
		if err != nil {
			continue
		}
		for _, p := range n.cfg.Panels {
			if p == n.cfg.Node {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			if err := n.call(ctx, p, "PUT", "/ha/v1/sync/"+f, b, nil); err != nil {
				log.Printf("ha: push %s to %s: %v", f, p, err)
			}
			cancel()
		}
	}
}

// standbyHandler answers public requests while this node is not the leader.
func standbyHandler(node string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "10")
		w.Header().Set("X-Argus-Standby", node)
		writeErr(w, 503, "standby node: the active panel is elsewhere")
	})
}

// runWitness serves only the voter API (argus-server witness).
func runWitness() {
	cfg, err := loadHAConfig()
	if err != nil || cfg == nil {
		fatalf("witness: %v (ARGUS_HA_NODE and the other ARGUS_HA_* variables are required)", err)
	}
	if cfg.isPanel(cfg.Node) {
		fatalf("witness: %s is listed in ARGUS_HA_PANELS", cfg.Node)
	}
	n := newHANode(cfg, "")
	log.Printf("ha: witness %s listening on %s (%d members, quorum %d)", cfg.Node, cfg.Listen, len(cfg.Order), cfg.quorum())
	srv := &http.Server{Addr: cfg.Listen, Handler: n.handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
