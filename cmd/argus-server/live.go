package main

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"argus/internal/proto"
)

const (
	histLen     = 1440 // 24h of 1-minute points
	pingHistLen = 2880 // 48h of 1-minute points
)

// Point is a 1-minute aggregate. Unset values are encoded as null by the API.
type StatPoint struct {
	T     int64   `json:"t"`
	CPU   float64 `json:"cpu"`
	Mem   float64 `json:"mem"` // percent
	Disk  float64 `json:"disk"`
	Rx    float64 `json:"rx"` // bytes/s
	Tx    float64 `json:"tx"`
	Load1 float64 `json:"load"`
}

type PingPoint struct {
	T    int64   `json:"t"`
	Ms   float64 `json:"ms"`
	Loss float64 `json:"loss"`
}

type SitePoint struct {
	T  int64   `json:"t"`
	OK float64 `json:"ok"` // fraction of probes that succeeded
	Ms float64 `json:"ms"`
}

type ring[T any] struct {
	Buf []T `json:"buf"`
	Max int `json:"max"`
}

func (r *ring[T]) add(v T) {
	r.Buf = append(r.Buf, v)
	if len(r.Buf) > r.Max {
		r.Buf = append(r.Buf[:0:0], r.Buf[len(r.Buf)-r.Max:]...)
	}
}

func (r *ring[T]) last() (T, bool) {
	var z T
	if len(r.Buf) == 0 {
		return z, false
	}
	return r.Buf[len(r.Buf)-1], true
}

// Live is the in-memory runtime state of one server.
type Live struct {
	Online    bool
	Since     time.Time // online/offline since
	LastSeen  time.Time
	IP        string
	AgentVer  string
	AgentTerm bool
	Host      proto.HostInfo
	State     proto.State
	conn      *agentConn

	acc     StatPoint // running sums for the current minute
	accN    int
	accMin  int64
	Stats   ring[StatPoint]
	Ping    map[string]*ring[PingPoint]
	PingNow map[string]proto.PingResult
	Traffic Traffic
}

type SiteLive struct {
	Results map[string]proto.HTTPResult // per probe server
	Status  string                      // up|down|unknown
	Since   time.Time
	Fails   int // consecutive failing evaluations
	Hist    ring[SitePoint]
	Daily   map[string][2]int // YYYY-MM-DD -> [ok, total] evaluations
	accOK   float64
	accMs   float64
	accN    int
	accMin  int64
}

type Runtime struct {
	mu    sync.RWMutex
	srv   map[string]*Live
	sites map[string]*SiteLive
}

func newRuntime() *Runtime {
	return &Runtime{srv: map[string]*Live{}, sites: map[string]*SiteLive{}}
}

// must be called with rt.mu held (write)
func (rt *Runtime) live(id string) *Live {
	l := rt.srv[id]
	if l == nil {
		l = &Live{Stats: ring[StatPoint]{Max: histLen}, Ping: map[string]*ring[PingPoint]{}, PingNow: map[string]proto.PingResult{}, Since: time.Now()}
		rt.srv[id] = l
	}
	if l.Ping == nil {
		l.Ping = map[string]*ring[PingPoint]{}
	}
	if l.PingNow == nil {
		l.PingNow = map[string]proto.PingResult{}
	}
	return l
}

func (rt *Runtime) site(id string) *SiteLive {
	s := rt.sites[id]
	if s == nil {
		s = &SiteLive{Results: map[string]proto.HTTPResult{}, Status: "unknown", Since: time.Now(), Hist: ring[SitePoint]{Max: histLen}, Daily: map[string][2]int{}}
		rt.sites[id] = s
	}
	if s.Results == nil {
		s.Results = map[string]proto.HTTPResult{}
	}
	if s.Daily == nil {
		s.Daily = map[string][2]int{}
	}
	return s
}

func pct(a, b uint64) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}

func (l *Live) addState(st proto.State) {
	l.State = st
	min := time.Now().Unix() / 60 * 60
	if l.accMin != 0 && min != l.accMin && l.accN > 0 {
		n := float64(l.accN)
		l.Stats.add(StatPoint{T: l.accMin, CPU: round2(l.acc.CPU / n), Mem: round2(l.acc.Mem / n), Disk: round2(l.acc.Disk / n),
			Rx: round2(l.acc.Rx / n), Tx: round2(l.acc.Tx / n), Load1: round2(l.acc.Load1 / n)})
		l.acc, l.accN = StatPoint{}, 0
	}
	l.accMin = min
	l.acc.CPU += st.CPU
	l.acc.Mem += pct(st.MemUsed, l.Host.MemTotal)
	l.acc.Disk += pct(st.DiskUsed, st.DiskTotal)
	l.acc.Rx += float64(st.NetRx)
	l.acc.Tx += float64(st.NetTx)
	l.acc.Load1 += st.Load1
	l.accN++
}

func (l *Live) addPing(rs []proto.PingResult) {
	t := time.Now().Unix() / 60 * 60
	for _, r := range rs {
		if len(r.ID) > 32 {
			continue
		}
		rg := l.Ping[r.ID]
		if rg == nil {
			if len(l.Ping) >= proto.MaxPingTargets*2 {
				continue
			}
			rg = &ring[PingPoint]{Max: pingHistLen}
			l.Ping[r.ID] = rg
		}
		rg.add(PingPoint{T: t, Ms: round2(r.Ms), Loss: round2(r.Loss)})
		l.PingNow[r.ID] = r
	}
}

func round2(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }

// ---------------- persistence of history ----------------

type histSnapshot struct {
	Servers map[string]struct {
		Stats ring[StatPoint]             `json:"stats"`
		Ping  map[string]*ring[PingPoint] `json:"ping"`
		Host  proto.HostInfo              `json:"host"`
		Last  time.Time                   `json:"last"`
		IP    string                      `json:"ip"`
		Traf  Traffic                     `json:"traffic"`
	} `json:"servers"`
	Sites map[string]struct {
		Hist   ring[SitePoint]   `json:"hist"`
		Daily  map[string][2]int `json:"daily"`
		Status string            `json:"status"`
		Since  time.Time         `json:"since"`
	} `json:"sites"`
}

func (rt *Runtime) save(dir string) error {
	rt.mu.RLock()
	var snap histSnapshot
	snap.Servers = map[string]struct {
		Stats ring[StatPoint]             `json:"stats"`
		Ping  map[string]*ring[PingPoint] `json:"ping"`
		Host  proto.HostInfo              `json:"host"`
		Last  time.Time                   `json:"last"`
		IP    string                      `json:"ip"`
		Traf  Traffic                     `json:"traffic"`
	}{}
	for id, l := range rt.srv {
		e := snap.Servers[id]
		e.Stats, e.Ping, e.Host, e.Last, e.IP, e.Traf = l.Stats, l.Ping, l.Host, l.LastSeen, l.IP, l.Traffic
		snap.Servers[id] = e
	}
	snap.Sites = map[string]struct {
		Hist   ring[SitePoint]   `json:"hist"`
		Daily  map[string][2]int `json:"daily"`
		Status string            `json:"status"`
		Since  time.Time         `json:"since"`
	}{}
	for id, s := range rt.sites {
		e := snap.Sites[id]
		e.Hist, e.Daily, e.Status, e.Since = s.Hist, s.Daily, s.Status, s.Since
		snap.Sites[id] = e
	}
	b, err := json.Marshal(&snap)
	rt.mu.RUnlock()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, "history.json.gz")
	f, err := os.OpenFile(p+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	if _, err := zw.Write(b); err != nil {
		f.Close()
		return err
	}
	zw.Close()
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (rt *Runtime) load(dir string) error {
	f, err := os.Open(filepath.Join(dir, "history.json.gz"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	var snap histSnapshot
	if err := json.NewDecoder(zr).Decode(&snap); err != nil {
		return err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for id, e := range snap.Servers {
		l := rt.live(id)
		l.Stats = e.Stats
		l.Stats.Max = histLen
		for k, v := range e.Ping {
			if v != nil {
				v.Max = pingHistLen
				l.Ping[k] = v
			}
		}
		l.Host, l.LastSeen, l.IP, l.Traffic = e.Host, e.Last, e.IP, e.Traf
		l.Since = e.Last
	}
	for id, e := range snap.Sites {
		s := rt.site(id)
		s.Hist = e.Hist
		s.Hist.Max = histLen
		if e.Daily != nil {
			s.Daily = e.Daily
		}
		s.Status, s.Since = e.Status, e.Since
	}
	return nil
}
