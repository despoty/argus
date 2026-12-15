package main

// End-to-end test: real argus-server routes over TLS + the real argus-agent binary.
// Covers enrollment, auth, CSRF, metrics, website checks (up and down), and the web terminal.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type tclient struct {
	t      *testing.T
	base   string
	hc     *http.Client
	cookie *http.Cookie
	csrf   string
}

func (c *tclient) do(method, path string, body any, csrf bool) (int, []byte) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.base)
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if csrf {
		req.Header.Set("X-Argus-CSRF", c.csrf)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	dl := time.Now().Add(timeout)
	for time.Now().Before(dl) {
		if cond() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	// build the real agent
	agentBin := filepath.Join(tmp, "argus-agent")
	if out, err := exec.Command("go", "build", "-o", agentBin, "../argus-agent").CombinedOutput(); err != nil {
		t.Fatalf("build agent: %v\n%s", err, out)
	}
	st, err := openStore(tmp)
	if err != nil {
		t.Fatal(err)
	}
	app := newApp(tmp, tmp, st)
	srv := httptest.NewTLSServer(securityHeaders(app.routes()))
	defer srv.Close()
	_ = st.Update(func(d *Data) error {
		d.Settings.PublicURL = srv.URL
		d.PingTargets = []PingTarget{{ID: "local", Name: "local", Host: "127.0.0.1", Port: mustPort(srv.URL), Color: "#ffffff"}}
		return nil
	})
	certFile := filepath.Join(tmp, "ca.pem")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)

	anon := &tclient{t: t, base: srv.URL, hc: srv.Client()}
	// --- unauthenticated access is refused
	if code, _ := anon.do("GET", "/api/admin/data", nil, false); code != 401 {
		t.Fatalf("admin data without session: %d", code)
	}
	if code, _ := anon.do("POST", "/api/admin/servers", map[string]any{"name": "x"}, false); code != 401 {
		t.Fatalf("create without session: %d", code)
	}
	// setup with a wrong code is refused
	if code, _ := anon.do("POST", "/api/setup", map[string]string{"code": "nope", "client_id": "0123456789ab", "client_secret": "01234567890123456789012"}, false); code != 403 {
		t.Fatalf("setup with bad code: %d", code)
	}

	// --- admin session (as if GitHub login succeeded)
	rec := httptest.NewRecorder()
	app.auth.newSession(rec, httptest.NewRequest("GET", "/", nil), "tester")
	adm := &tclient{t: t, base: srv.URL, hc: srv.Client(), cookie: rec.Result().Cookies()[0]}
	_, me := adm.do("GET", "/api/me", nil, false)
	var mej struct{ CSRF string }
	_ = json.Unmarshal(me, &mej)
	adm.csrf = mej.CSRF
	if code, _ := adm.do("POST", "/api/admin/servers", map[string]any{"name": "x"}, false); code != 403 {
		t.Fatalf("write without CSRF token must be refused, got %d", code)
	}
	code, b := adm.do("POST", "/api/admin/servers", map[string]any{"name": "test-box", "country": "de", "lat": 50, "lon": 8, "terminal_enabled": true}, true)
	if code != 200 {
		t.Fatalf("create server: %d %s", code, b)
	}
	var cr struct {
		ID      string
		Install map[string]string
	}
	_ = json.Unmarshal(b, &cr)
	tok := regexp.MustCompile(`--token (\w+)`).FindStringSubmatch(cr.Install["cmd"])[1]

	// --- enroll the real agent (with terminal allowed) and run it
	agentCfg := filepath.Join(tmp, "agent.json")
	env := append(os.Environ(), "SSL_CERT_FILE="+certFile)
	enroll := exec.Command(agentBin, "enroll", "--server", srv.URL, "--token", tok, "--terminal", "--config", agentCfg)
	enroll.Env = env
	if out, err := enroll.CombinedOutput(); err != nil {
		t.Fatalf("enroll: %v %s", err, out)
	}
	// the token is single-use
	again := exec.Command(agentBin, "enroll", "--server", srv.URL, "--token", tok, "--config", filepath.Join(tmp, "x.json"))
	again.Env = env
	if err := again.Run(); err == nil {
		t.Fatal("enrollment token was accepted twice")
	}
	run := exec.Command(agentBin, "run", "--config", agentCfg)
	run.Env = env
	var agentLog bytes.Buffer
	run.Stdout, run.Stderr = &agentLog, &agentLog
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Process.Kill(); _ = run.Wait(); t.Logf("agent log:\n%s", agentLog.String()) }()

	type ov struct {
		Servers []struct {
			ID     string
			Online bool
			State  *struct{ CPU float64 } `json:"state"`
			Ping   map[string]struct{ Ms, Loss float64 }
		}
		Sites []struct {
			ID, Status string
			Probes     int `json:"probes"`
		}
	}
	getOV := func() ov {
		_, b := adm.do("GET", "/api/overview", nil, false)
		var o ov
		_ = json.Unmarshal(b, &o)
		return o
	}
	waitFor(t, "agent online with metrics and ping", 30*time.Second, func() bool {
		o := getOV()
		return len(o.Servers) == 1 && o.Servers[0].Online && o.Servers[0].State != nil && o.Servers[0].Ping["local"].Loss == 0 && o.Servers[0].Ping["local"].Ms > 0
	})

	// --- a forged agent credential is refused
	bad, _ := http.NewRequest("GET", srv.URL+"/api/agent/ws", nil)
	bad.Header.Set("Authorization", "Bearer "+cr.ID+"."+strings.Repeat("0", 64))
	if resp, err := srv.Client().Do(bad); err != nil || resp.StatusCode != 401 {
		t.Fatalf("forged agent secret must be 401")
	}

	// --- website monitoring: up, then down after N failures
	var healthy atomic.Bool
	healthy.Store(true)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			fmt.Fprint(w, "hello argus")
		} else {
			w.WriteHeader(503)
		}
	}))
	defer target.Close()
	code, b = adm.do("POST", "/api/admin/sites", map[string]any{"name": "t", "url": target.URL, "interval_s": 30, "keyword": "argus", "enabled": true, "public": true}, true)
	if code != 200 {
		t.Fatalf("create site: %d %s", code, b)
	}
	var sr struct{ ID string }
	_ = json.Unmarshal(b, &sr)
	waitFor(t, "first website result", 20*time.Second, func() bool {
		app.rt.mu.RLock()
		defer app.rt.mu.RUnlock()
		sl := app.rt.sites[sr.ID]
		return sl != nil && len(sl.Results) == 1
	})
	app.alerts.evaluate()
	if o := getOV(); o.Sites[0].Status != "up" {
		t.Fatalf("site should be up, got %s", o.Sites[0].Status)
	}
	healthy.Store(false)
	// force fresh failing results without waiting for the 30 s interval
	app.hub.pushConfigAll()
	waitFor(t, "failing website result", 20*time.Second, func() bool {
		app.rt.mu.RLock()
		defer app.rt.mu.RUnlock()
		for _, r := range app.rt.sites[sr.ID].Results {
			return !r.OK
		}
		return false
	})
	for i := 0; i < 3; i++ {
		app.alerts.evaluate()
	}
	if o := getOV(); o.Sites[0].Status != "down" {
		t.Fatalf("site should be down after 3 failures, got %s", o.Sites[0].Status)
	}

	// --- terminal: refused while the global switch is off
	if code, _ := adm.do("POST", "/api/admin/servers/"+cr.ID+"/terminal", map[string]any{}, true); code != 403 {
		t.Fatalf("terminal must be refused when globally disabled, got %d", code)
	}
	adm.do("PUT", "/api/admin/settings", map[string]any{"title": "T", "terminal_enabled": true, "ping_interval_s": 60}, true)
	code, b = adm.do("POST", "/api/admin/servers/"+cr.ID+"/terminal", map[string]any{}, true)
	if code != 200 {
		t.Fatalf("terminal create: %d %s", code, b)
	}
	var tr struct{ SID string }
	_ = json.Unmarshal(b, &tr)
	// cross-site websocket (foreign Origin) is refused
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Cookie", adm.cookie.Name+"="+adm.cookie.Value)
	hdr.Set("Origin", "https://evil.example")
	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/api/admin/term?sid=" + tr.SID
	if _, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: srv.Client(), HTTPHeader: hdr}); err == nil {
		t.Fatal("cross-origin terminal websocket must be refused")
	}
	// that attempt consumed the session id; open a new one with the right Origin
	_, b = adm.do("POST", "/api/admin/servers/"+cr.ID+"/terminal", map[string]any{}, true)
	_ = json.Unmarshal(b, &tr)
	hdr.Set("Origin", srv.URL)
	wsURL = "wss" + strings.TrimPrefix(srv.URL, "https") + "/api/admin/term?sid=" + tr.SID
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: srv.Client(), HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("terminal dial: %v", err)
	}
	defer c.CloseNow()
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"t":"resize","c":100,"r":30}`))
	_ = c.Write(ctx, websocket.MessageBinary, []byte("echo ARGUS_$((40+2))_OK; stty size\n"))
	var out strings.Builder
	for !strings.Contains(out.String(), "ARGUS_42_OK") || !strings.Contains(out.String(), "30 100") {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("terminal read: %v (got %q)", err, out.String())
		}
		out.Write(data)
	}
	t.Logf("terminal works: resize + command output received")

	// --- local control socket: list + exec through the same terminal channel
	app.serveControl(controlPath(tmp))
	list, err := ctlListServers(tmp)
	if err != nil || len(list) != 1 || !list[0].Terminal {
		t.Fatalf("control servers: %v %+v", err, list)
	}
	script := "echo \"it's a 'quoted' $((6*7))\"\nfor i in 1 2 3; do printf 'line%s\\n' $i; done\necho to-stderr >&2\n: " + strings.Repeat("x", 6000) + "\nexit 3"
	out2, code2, err := runRemote(tmp, list[0], script, 30*time.Second)
	if err != nil {
		t.Fatalf("exec: %v (out %q)", err, out2)
	}
	if want := "it's a 'quoted' 42\nline1\nline2\nline3\nto-stderr\n"; out2 != want || code2 != 3 {
		t.Fatalf("exec: got %q exit %d, want %q exit 3", out2, code2, want)
	}
	t.Logf("control exec works: output and exit code round-trip")

	// --- per-server switch off -> refused again
	code, _ = adm.do("PUT", "/api/admin/servers/"+cr.ID, map[string]any{"name": "test-box", "terminal_enabled": false}, true)
	if code != 200 {
		t.Fatalf("update server: %d", code)
	}
	if code, _ := adm.do("POST", "/api/admin/servers/"+cr.ID+"/terminal", map[string]any{}, true); code != 403 {
		t.Fatalf("terminal must be refused when per-server switch is off, got %d", code)
	}
	// unknown JSON fields are rejected
	if code, _ := adm.do("PUT", "/api/admin/servers/"+cr.ID, map[string]any{"name": "x", "secret_hash": "aa"}, true); code != 400 {
		t.Fatalf("unknown fields must be rejected, got %d", code)
	}
	// guest view hides admin-only fields
	_, pub := anon.do("GET", "/api/overview", nil, false)
	if strings.Contains(string(pub), `"ip"`) || strings.Contains(string(pub), "agent_ver") {
		t.Fatalf("guest overview leaks admin fields: %s", pub)
	}
	// audit trail recorded the terminal session
	_, au := adm.do("GET", "/api/admin/audit", nil, false)
	if !strings.Contains(string(au), "terminal.open") {
		t.Fatal("terminal session not audited")
	}
}

func mustPort(u string) int {
	var p int
	fmt.Sscanf(u[strings.LastIndex(u, ":")+1:], "%d", &p)
	return p
}
