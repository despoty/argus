package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVoterGrant(t *testing.T) {
	v := &voter{}
	if ok, _, _ := v.grant("a", time.Second); !ok {
		t.Fatal("first grant")
	}
	if ok, h, _ := v.grant("b", time.Second); ok || h != "a" {
		t.Fatal("a holds the lease; b must be refused")
	}
	if ok, _, _ := v.grant("a", time.Second); !ok {
		t.Fatal("holder renews")
	}
	v.release("a")
	if ok, _, _ := v.grant("b", time.Second); !ok {
		t.Fatal("released lease goes to b")
	}
	q := &voter{quiet: time.Now().Add(time.Hour)}
	if ok, _, _ := q.grant("a", time.Second); ok {
		t.Fatal("a restarted voter must stay quiet for one lease period")
	}
}

type haCluster struct {
	nodes   map[string]*haNode
	servers map[string]*httptest.Server
	mu      sync.Mutex
	events  []string // "promote:x" / "exit:x", in order
	dead    map[string]bool
}

func (c *haCluster) log(e string) { c.mu.Lock(); c.events = append(c.events, e); c.mu.Unlock() }

func (c *haCluster) leaders() []string {
	var out []string
	for name, n := range c.nodes {
		c.mu.Lock()
		dead := c.dead[name]
		c.mu.Unlock()
		if !dead && n.isLeader() {
			out = append(out, name)
		}
	}
	return out
}

func (c *haCluster) kill(name string) {
	c.mu.Lock()
	c.dead[name] = true
	c.mu.Unlock()
	c.nodes[name].isolated.Store(true)
	close(c.nodes[name].stop)
}

func newHACluster(t *testing.T) *haCluster {
	haLease, haTick, haMargin, haPrioWait = 900*time.Millisecond, 150*time.Millisecond, 200*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() {
		haLease, haTick, haMargin, haPrioWait = 15*time.Second, 3*time.Second, 3*time.Second, 10*time.Second
	})
	names := []string{"alpha", "beta", "w1", "w2"}
	c := &haCluster{nodes: map[string]*haNode{}, servers: map[string]*httptest.Server{}, dead: map[string]bool{}}
	handlers := map[string]*swapHandler{}
	peers := []string{}
	for _, n := range names {
		h := &swapHandler{}
		handlers[n] = h
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		c.servers[n] = s
		peers = append(peers, n+"="+s.URL)
	}
	for _, name := range names {
		t.Setenv("ARGUS_HA_NODE", name)
		t.Setenv("ARGUS_HA_PEERS", strings.Join(peers, ","))
		t.Setenv("ARGUS_HA_PANELS", "alpha,beta")
		t.Setenv("ARGUS_HA_LISTEN", "127.0.0.1:0")
		t.Setenv("ARGUS_HA_SECRET", "test-secret-0123456789abcdef")
		cfg, err := loadHAConfig()
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		n := newHANode(cfg, dir)
		n.v.quiet = time.Time{}
		n.exit = func(code int) {
			c.log("exit:" + name)
			n.mu.Lock()
			n.leader = false
			n.mu.Unlock()
		}
		n.promote = func() {
			c.log("promote:" + name)
			_ = os.WriteFile(filepath.Join(dir, "data.json"), []byte(`{"from":"`+name+`"}`), 0o600)
		}
		handlers[name].set(n.handler())
		c.nodes[name] = n
	}
	// both panel nodes start with replicated data
	for _, p := range []string{"alpha", "beta"} {
		_ = os.WriteFile(filepath.Join(c.nodes[p].dataDir, "data.json"), []byte(`{}`), 0o600)
	}
	for _, p := range []string{"alpha", "beta"} {
		go c.nodes[p].run()
	}
	t.Cleanup(func() {
		for _, p := range []string{"alpha", "beta"} {
			c.mu.Lock()
			dead := c.dead[p]
			c.mu.Unlock()
			if !dead {
				close(c.nodes[p].stop)
			}
		}
	})
	return c
}

func waitUntil(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// watchSplitBrain fails the test if two live nodes ever both act as leader.
func watchSplitBrain(t *testing.T, c *haCluster) func() {
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			if l := c.leaders(); len(l) > 1 {
				t.Errorf("split brain: %v", l)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return func() { stop.Store(true); <-done }
}

func TestHAFailoverAndSync(t *testing.T) {
	c := newHACluster(t)
	stopWatch := watchSplitBrain(t, c)
	defer stopWatch()

	waitUntil(t, "alpha (priority 0) to lead", 5*time.Second, func() bool { l := c.leaders(); return len(l) == 1 && l[0] == "alpha" })

	// replication: the leader's data reaches the standby; the standby refuses other senders
	alpha, beta := c.nodes["alpha"], c.nodes["beta"]
	_ = os.WriteFile(filepath.Join(alpha.dataDir, "data.json"), []byte(`{"v":42}`), 0o600)
	alpha.pushFiles(nil, false)
	if b, _ := os.ReadFile(filepath.Join(beta.dataDir, "data.json")); string(b) != `{"v":42}` {
		t.Fatalf("standby did not receive data: %q", b)
	}
	if st := beta.status(); st.Role != "standby" || st.Holder != "alpha" || st.SyncedMs < 0 {
		t.Fatalf("standby status: %+v", st)
	}

	// remote control: a witness finds the leader and reaches its control API
	alpha.ctl.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.URL.Path + " via " + r.Header.Get("X-Argus-Via")))
	}))
	wit := c.nodes["w1"]
	if l := wit.findLeader(); l != "alpha" {
		t.Fatalf("witness sees leader %q", l)
	}
	cl := &http.Client{Transport: &haCtlTransport{base: wit.cfg.Peers["alpha"], secret: wit.cfg.Secret, node: "w1"}}
	resp, err := cl.Get("http://argus/v1/servers")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "/v1/servers via w1" {
		t.Fatalf("remote control got %q", b)
	}
	bad := &http.Client{Transport: &haCtlTransport{base: wit.cfg.Peers["alpha"], secret: "wrong-secret-xxxxxxxxxxxxxxx", node: "w1"}}
	if resp, err := bad.Get("http://argus/v1/servers"); err != nil || resp.StatusCode != 401 {
		t.Fatalf("wrong secret must be refused: %v %v", err, resp.StatusCode)
	}

	// the leader dies: beta takes over after the lease runs out
	c.kill("alpha")
	waitUntil(t, "beta to take over", 10*time.Second, func() bool { l := c.leaders(); return len(l) == 1 && l[0] == "beta" })
}

func TestHAPartitionedLeaderStepsDownFirst(t *testing.T) {
	c := newHACluster(t)
	waitUntil(t, "alpha to lead", 5*time.Second, func() bool { l := c.leaders(); return len(l) == 1 && l[0] == "alpha" })

	// cut alpha off from everyone, but keep it running: it must step down before beta promotes
	c.nodes["alpha"].isolated.Store(true)
	waitUntil(t, "beta to take over", 10*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, e := range c.events {
			if e == "promote:beta" {
				return true
			}
		}
		return false
	})
	c.mu.Lock()
	ev := strings.Join(c.events, " ")
	c.mu.Unlock()
	iExit, iProm := strings.Index(ev, "exit:alpha"), strings.Index(ev, "promote:beta")
	if iExit < 0 || iExit > iProm {
		t.Fatalf("partitioned leader must step down before the standby promotes; events: %s", ev)
	}
	t.Logf("events: %s", ev)
}
