package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"argus/internal/proto"
)

// ---------------- public overview (cached, shared by all guests) ----------------

type cache struct {
	mu   sync.Mutex
	at   time.Time
	body []byte
}

func (c *cache) get(ttl time.Duration, build func() []byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.body == nil || time.Since(c.at) > ttl {
		c.body, c.at = build(), time.Now()
	}
	return c.body
}

type pubServer struct {
	ID        string                      `json:"id"`
	Name      string                      `json:"name"`
	Tag       string                      `json:"tag"`
	Order     int                         `json:"order"`
	Location  string                      `json:"location"`
	Country   string                      `json:"country"`
	Lat       float64                     `json:"lat"`
	Lon       float64                     `json:"lon"`
	Bandwidth string                      `json:"bandwidth"`
	TrafficGB float64                     `json:"traffic_gb"`
	Traffic   *pubTraffic                 `json:"traffic,omitempty"`
	Online    bool                        `json:"online"`
	Since     int64                       `json:"since"`
	LastSeen  int64                       `json:"last_seen"`
	Host      *proto.HostInfo             `json:"host,omitempty"`
	State     *proto.State                `json:"state,omitempty"`
	Ping      map[string]proto.PingResult `json:"ping"`
	Billing   map[string]any              `json:"billing"`
	// admin only
	IP        string `json:"ip,omitempty"`
	AgentVer  string `json:"agent_ver,omitempty"`
	AgentTerm bool   `json:"agent_term,omitempty"`
	Hidden    bool   `json:"hidden,omitempty"`
	Enrolled  bool   `json:"enrolled,omitempty"`
	TermOn    bool   `json:"terminal_enabled,omitempty"`
}

type pubSite struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Host     string    `json:"host"`
	Status   string    `json:"status"`
	Since    int64     `json:"since"`
	Up24     float64   `json:"up24"`
	Up30     float64   `json:"up30"`
	Ms       float64   `json:"ms"`
	CertDays int       `json:"cert_days"`
	ProbesOK int       `json:"probes_ok"`
	Probes   int       `json:"probes"`
	Daily    []float64 `json:"daily"` // last 30 days uptime, -1 = no data
	Public   bool      `json:"public,omitempty"`
}

func (app *App) buildOverview(admin bool) []byte {
	var servers []ServerCfg
	var sites []Site
	var targets []PingTarget
	var title string
	var termGlobal bool
	app.store.View(func(d *Data) {
		for _, s := range d.Servers {
			if admin || !s.Hidden {
				servers = append(servers, *s)
			}
		}
		for _, s := range d.Sites {
			if admin || (s.Public && s.Enabled) {
				sites = append(sites, *s)
			}
		}
		targets = append(targets, d.PingTargets...)
		title, termGlobal = d.Settings.Title, d.Settings.TerminalEnabled
	})
	sort.SliceStable(servers, func(i, j int) bool { return servers[i].Order < servers[j].Order })
	sort.SliceStable(sites, func(i, j int) bool { return sites[i].Order < sites[j].Order })
	now := time.Now()
	out := struct {
		Title    string              `json:"title"`
		Now      int64               `json:"now"`
		Targets  []map[string]string `json:"targets"`
		Servers  []pubServer         `json:"servers"`
		Sites    []pubSite           `json:"sites"`
		Terminal bool                `json:"terminal,omitempty"`
	}{Title: title, Now: now.Unix(), Servers: []pubServer{}, Sites: []pubSite{}}
	if admin {
		out.Terminal = termGlobal
	}
	for _, t := range targets {
		out.Targets = append(out.Targets, map[string]string{"id": t.ID, "name": t.Name, "color": t.Color})
	}

	app.rt.mu.RLock()
	for _, s := range servers {
		p := pubServer{ID: s.ID, Name: s.Name, Tag: s.Tag, Order: s.Order, Location: s.Location, Country: s.CountryCode,
			Lat: s.Lat, Lon: s.Lon, Bandwidth: s.Bandwidth, TrafficGB: s.TrafficLimitGB, Ping: map[string]proto.PingResult{}}
		b := map[string]any{"cycle": s.Billing.Cycle, "amount": s.Billing.Amount, "auto_renew": s.Billing.AutoRenew, "start": s.Billing.Start}
		if end, ok := nextBillingEnd(s.Billing, now); ok {
			b["end"] = end.Format("2006-01-02")
			b["days_left"] = int(time.Until(end).Hours() / 24)
		}
		p.Billing = b
		if l := app.rt.srv[s.ID]; l != nil {
			p.Traffic = makePubTraffic(&s, l.Traffic, now)
			p.Online, p.Since, p.LastSeen = l.Online, l.Since.Unix(), l.LastSeen.Unix()
			if l.LastSeen.IsZero() {
				p.LastSeen = 0
			}
			h, st := l.Host, l.State
			p.Host, p.State = &h, &st
			for k, v := range l.PingNow {
				p.Ping[k] = v
			}
			if admin {
				p.IP, p.AgentVer, p.AgentTerm = l.IP, l.AgentVer, l.AgentTerm
			}
		}
		if admin {
			p.Hidden, p.Enrolled, p.TermOn = s.Hidden, s.SecretHash != "", s.TerminalEnabled
		}
		out.Servers = append(out.Servers, p)
	}
	for _, s := range sites {
		ps := pubSite{ID: s.ID, Name: s.Name, Status: "unknown", CertDays: -1, Public: admin && s.Public}
		if u, err := url.Parse(s.URL); err == nil {
			ps.Host = u.Host
		}
		if sl := app.rt.sites[s.ID]; sl != nil {
			ps.Status, ps.Since = sl.Status, sl.Since.Unix()
			var ok24, n24 float64
			var msSum float64
			var msN int
			for _, p := range sl.Hist.Buf {
				ok24 += p.OK
				n24++
				if p.Ms > 0 {
					msSum += p.Ms
					msN++
				}
			}
			if n24 > 0 {
				ps.Up24 = round2(100 * ok24 / n24)
			}
			if msN > 0 {
				ps.Ms = round2(msSum / float64(msN))
			}
			var ok30, n30 int
			for i := 29; i >= 0; i-- {
				dc, has := sl.Daily[now.AddDate(0, 0, -i).Format("2006-01-02")]
				if !has || dc[1] == 0 {
					ps.Daily = append(ps.Daily, -1)
					continue
				}
				ok30 += dc[0]
				n30 += dc[1]
				ps.Daily = append(ps.Daily, round2(100*float64(dc[0])/float64(dc[1])))
			}
			if n30 > 0 {
				ps.Up30 = round2(100 * float64(ok30) / float64(n30))
			}
			iv := s.IntervalS
			if iv < 30 {
				iv = 60
			}
			for probe, r := range sl.Results {
				if now.Sub(time.Unix(r.At, 0)) > time.Duration(iv*3)*time.Second || (len(s.Probes) > 0 && !contains(s.Probes, probe)) {
					continue
				}
				ps.Probes++
				if r.OK {
					ps.ProbesOK++
				}
				if r.CertDays >= 0 && (ps.CertDays < 0 || r.CertDays < ps.CertDays) {
					ps.CertDays = r.CertDays
				}
			}
		}
		out.Sites = append(out.Sites, ps)
	}
	app.rt.mu.RUnlock()
	b, _ := json.Marshal(out)
	return b
}

func (app *App) handleOverview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if s, _ := app.auth.current(r); s != nil {
		_, _ = w.Write(app.buildOverview(true))
		return
	}
	_, _ = w.Write(app.pubCache.get(2*time.Second, func() []byte { return app.buildOverview(false) }))
}

func (app *App) handleHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	admin := false
	if s, _ := app.auth.current(r); s != nil {
		admin = true
	}
	visible := false
	app.store.View(func(d *Data) {
		if s := d.server(id); s != nil && (admin || !s.Hidden) {
			visible = true
		}
	})
	if !visible {
		writeErr(w, 404, "not found")
		return
	}
	app.histMu.Lock()
	c := app.histCache[id]
	if c == nil {
		c = &cache{}
		app.histCache[id] = c
	}
	app.histMu.Unlock()
	body := c.get(30*time.Second, func() []byte {
		app.rt.mu.RLock()
		defer app.rt.mu.RUnlock()
		out := map[string]any{"stats": []StatPoint{}, "ping": map[string][]PingPoint{}}
		if l := app.rt.srv[id]; l != nil {
			out["stats"] = l.Stats.Buf
			pm := map[string][]PingPoint{}
			for k, v := range l.Ping {
				pm[k] = v.Buf
			}
			out["ping"] = pm
		}
		b, _ := json.Marshal(out)
		return b
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

func (app *App) handleSiteHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	admin := false
	if s, _ := app.auth.current(r); s != nil {
		admin = true
	}
	var site *Site
	app.store.View(func(d *Data) {
		if s := d.site(id); s != nil && (admin || s.Public) {
			cp := *s
			site = &cp
		}
	})
	if site == nil {
		writeErr(w, 404, "not found")
		return
	}
	app.rt.mu.RLock()
	out := map[string]any{"hist": []SitePoint{}}
	if sl := app.rt.sites[id]; sl != nil {
		out["hist"] = sl.Hist.Buf
		if admin { // per-probe detail only for the admin
			probes := []map[string]any{}
			for pid, r := range sl.Results {
				probes = append(probes, map[string]any{"server": pid, "ok": r.OK, "code": r.Code, "ms": r.Ms, "err": r.Err, "at": r.At, "cert_days": r.CertDays})
			}
			out["probes"] = probes
		}
	}
	app.rt.mu.RUnlock()
	writeJSON(w, 200, out)
}

// ---------------- admin ----------------

func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	return "••••••" + s[max(0, len(s)-4):]
}

func (app *App) handleAdminData(w http.ResponseWriter, r *http.Request) {
	var out map[string]any
	app.store.View(func(d *Data) {
		al := d.Alerts
		al.TelegramToken = maskSecret(al.TelegramToken)
		servers := []ServerCfg{}
		for _, s := range d.Servers {
			c := *s
			c.SecretHash = ""
			servers = append(servers, c)
		}
		out = map[string]any{
			"settings": map[string]any{"title": d.Settings.Title, "public_url": d.Settings.PublicURL, "admin_login": d.Settings.AdminLogin,
				"terminal_enabled": d.Settings.TerminalEnabled, "ping_interval_s": d.Settings.PingIntervalS, "github_client_id": d.Settings.GitHubClientID},
			"servers": servers, "sites": d.Sites, "ping_targets": d.PingTargets, "alerts": al,
		}
	})
	writeJSON(w, 200, out)
}

var ccRe = regexp.MustCompile(`^[a-z]{0,2}$`)

type serverReq struct {
	Name            string  `json:"name"`
	Tag             string  `json:"tag"`
	Order           int     `json:"order"`
	Hidden          bool    `json:"hidden"`
	Location        string  `json:"location"`
	Country         string  `json:"country"`
	Lat             float64 `json:"lat"`
	Lon             float64 `json:"lon"`
	GeoManual       bool    `json:"geo_manual"`
	Bandwidth       string  `json:"bandwidth"`
	TrafficGB       float64 `json:"traffic_gb"`
	TrafficResetDay int     `json:"traffic_reset_day"`
	TrafficMode     string  `json:"traffic_mode"`
	Billing         Billing `json:"billing"`
	TerminalEnabled bool    `json:"terminal_enabled"`
}

func (q *serverReq) validate() string {
	q.Name, q.Tag, q.Location, q.Bandwidth = clip(q.Name, 64), clip(q.Tag, 32), clip(q.Location, 64), clip(q.Bandwidth, 32)
	q.Country = strings.ToLower(strings.TrimSpace(q.Country))
	q.Billing.Amount, q.Billing.Start, q.Billing.End = clip(q.Billing.Amount, 32), clip(q.Billing.Start, 10), clip(q.Billing.End, 10)
	switch {
	case q.Name == "":
		return "名称不能为空"
	case !ccRe.MatchString(q.Country):
		return "国家代码应为两位字母"
	case q.Lat < -90 || q.Lat > 90 || q.Lon < -180 || q.Lon > 180:
		return "经纬度超出范围"
	case q.TrafficResetDay < 0 || q.TrafficResetDay > 31:
		return "流量重置日应为 1-31（0 表示跟随账单日）"
	case !map[string]bool{"": true, "sum": true, "out": true, "in": true, "max": true}[q.TrafficMode]:
		return "无效的流量计算方式"
	}
	for _, d := range []string{q.Billing.Start, q.Billing.End} {
		if d != "" {
			if _, err := time.Parse("2006-01-02", d); err != nil {
				return "日期格式应为 YYYY-MM-DD"
			}
		}
	}
	if !map[string]bool{"": true, "month": true, "quarter": true, "halfyear": true, "year": true, "2year": true, "3year": true, "once": true, "free": true}[q.Billing.Cycle] {
		return "无效的计费周期"
	}
	return ""
}

func (q *serverReq) apply(s *ServerCfg) {
	s.Name, s.Tag, s.Order, s.Hidden, s.GeoManual = q.Name, q.Tag, q.Order, q.Hidden, q.GeoManual
	if q.GeoManual {
		s.Location, s.CountryCode, s.Lat, s.Lon = q.Location, q.Country, q.Lat, q.Lon
	}
	s.Bandwidth, s.TrafficLimitGB, s.Billing, s.TerminalEnabled = q.Bandwidth, q.TrafficGB, q.Billing, q.TerminalEnabled
	s.TrafficResetDay, s.TrafficMode = q.TrafficResetDay, q.TrafficMode
}

func (app *App) installInfo(serverID string) (map[string]string, error) {
	tok := randHex(24)
	var pub string
	err := app.store.Update(func(d *Data) error {
		if d.server(serverID) == nil {
			return fmt.Errorf("not found")
		}
		// one live token per server
		keep := d.Enrollments[:0]
		for _, e := range d.Enrollments {
			if e.ServerID != serverID && time.Now().Before(e.Expires) {
				keep = append(keep, e)
			}
		}
		d.Enrollments = append(keep, Enrollment{TokenHash: sha256Hex(tok), ServerID: serverID, Expires: time.Now().Add(24 * time.Hour)})
		pub = d.Settings.PublicURL
		return nil
	})
	if err != nil {
		return nil, err
	}
	base := fmt.Sprintf("curl -fsSL %s/install.sh | sudo bash -s -- --token %s", pub, tok)
	plain := strings.Replace(base, "| sudo bash", "| bash", 1)
	return map[string]string{"cmd": base, "cmd_terminal": base + " --terminal", "cmd_unraid": plain, "cmd_unraid_terminal": plain + " --terminal", "expires": time.Now().Add(24 * time.Hour).Format("2006-01-02 15:04")}, nil
}

func (app *App) actor(r *http.Request) string {
	if s, _ := app.auth.current(r); s != nil {
		return s.Login
	}
	return "-"
}

func (app *App) handleServerCreate(w http.ResponseWriter, r *http.Request) {
	var q serverReq
	if !readJSON(w, r, 16<<10, &q) {
		return
	}
	if msg := q.validate(); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	s := &ServerCfg{ID: randHex(6), CreatedAt: time.Now()}
	q.apply(s)
	err := app.store.Update(func(d *Data) error {
		if len(d.Servers) >= 500 {
			return fmt.Errorf("too many servers")
		}
		d.Servers = append(d.Servers, s)
		return nil
	})
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	app.store.Audit(clientIP(r), app.actor(r), "server.create", s.Name)
	inst, _ := app.installInfo(s.ID)
	writeJSON(w, 200, map[string]any{"id": s.ID, "install": inst})
}

func (app *App) handleServerUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var q serverReq
	if !readJSON(w, r, 16<<10, &q) {
		return
	}
	if msg := q.validate(); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	err := app.store.Update(func(d *Data) error {
		s := d.server(id)
		if s == nil {
			return fmt.Errorf("not found")
		}
		q.apply(s)
		return nil
	})
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	app.store.Audit(clientIP(r), app.actor(r), "server.update", q.Name+fmt.Sprintf(" (terminal=%v)", q.TerminalEnabled))
	if !q.GeoManual { // switched (back) to automatic: place it now if it is connected
		app.rt.mu.RLock()
		ip := ""
		if l := app.rt.srv[id]; l != nil {
			ip = l.IP
		}
		app.rt.mu.RUnlock()
		if ip != "" {
			app.locate(id, ip)
		}
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (app *App) handleServerDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var name string
	err := app.store.Update(func(d *Data) error {
		for i, s := range d.Servers {
			if s.ID == id {
				name = s.Name
				d.Servers = append(d.Servers[:i], d.Servers[i+1:]...)
				for _, site := range d.Sites {
					site.Probes = removeStr(site.Probes, id)
				}
				return nil
			}
		}
		return fmt.Errorf("not found")
	})
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	app.rt.mu.Lock()
	if l := app.rt.srv[id]; l != nil && l.conn != nil {
		l.conn.stop()
	}
	delete(app.rt.srv, id)
	app.rt.mu.Unlock()
	app.store.Audit(clientIP(r), app.actor(r), "server.delete", name)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func removeStr(xs []string, s string) []string {
	out := xs[:0]
	for _, x := range xs {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

func (app *App) handleServerInstall(w http.ResponseWriter, r *http.Request) {
	inst, err := app.installInfo(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	app.store.Audit(clientIP(r), app.actor(r), "server.install_token", r.PathValue("id"))
	writeJSON(w, 200, inst)
}

type siteReq struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Method    string   `json:"method"`
	IntervalS int      `json:"interval_s"`
	TimeoutS  int      `json:"timeout_s"`
	ExpectMin int      `json:"expect_min"`
	ExpectMax int      `json:"expect_max"`
	Keyword   string   `json:"keyword"`
	Probes    []string `json:"probes"`
	Enabled   bool     `json:"enabled"`
	Public    bool     `json:"public"`
	Order     int      `json:"order"`
}

func (q *siteReq) validate(d *Data) string {
	q.Name, q.Keyword = clip(q.Name, 64), clip(q.Keyword, 128)
	q.URL = strings.TrimSpace(q.URL)
	u, err := url.Parse(q.URL)
	if q.Name == "" {
		return "名称不能为空"
	}
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(q.URL) > 512 {
		return "URL 必须是 http(s):// 开头的完整地址"
	}
	q.Method = strings.ToUpper(q.Method)
	if q.Method != "HEAD" {
		q.Method = "GET"
	}
	if q.IntervalS < 30 || q.IntervalS > 3600 {
		q.IntervalS = 60
	}
	if q.TimeoutS < 1 || q.TimeoutS > 60 {
		q.TimeoutS = 10
	}
	if q.ExpectMin == 0 && q.ExpectMax == 0 {
		q.ExpectMin, q.ExpectMax = 200, 399
	}
	if q.ExpectMin < 100 || q.ExpectMax > 599 || q.ExpectMin > q.ExpectMax {
		return "期望状态码范围无效"
	}
	var probes []string
	for _, p := range q.Probes {
		if d.server(p) != nil && !contains(probes, p) {
			probes = append(probes, p)
		}
	}
	q.Probes = probes
	return ""
}

func (q *siteReq) apply(s *Site) {
	s.Name, s.URL, s.Method, s.IntervalS, s.TimeoutS = q.Name, q.URL, q.Method, q.IntervalS, q.TimeoutS
	s.ExpectMin, s.ExpectMax, s.Keyword, s.Probes, s.Enabled, s.Public, s.Order = q.ExpectMin, q.ExpectMax, q.Keyword, q.Probes, q.Enabled, q.Public, q.Order
}

func (app *App) handleSiteSave(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id") // empty for create
	var q siteReq
	if !readJSON(w, r, 16<<10, &q) {
		return
	}
	var msg string
	err := app.store.Update(func(d *Data) error {
		if msg = q.validate(d); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		if id == "" {
			if len(d.Sites) >= proto.MaxHTTPChecks {
				msg = "网站数量已达上限"
				return fmt.Errorf("%s", msg)
			}
			s := &Site{ID: randHex(6)}
			q.apply(s)
			d.Sites = append(d.Sites, s)
			id = s.ID
			return nil
		}
		s := d.site(id)
		if s == nil {
			msg = "not found"
			return fmt.Errorf("%s", msg)
		}
		q.apply(s)
		return nil
	})
	if err != nil {
		writeErr(w, 400, msg)
		return
	}
	app.rt.mu.Lock()
	if sl := app.rt.sites[id]; sl != nil {
		sl.Results = map[string]proto.HTTPResult{} // assignment may have changed
	}
	app.rt.mu.Unlock()
	app.hub.pushConfigAll()
	app.store.Audit(clientIP(r), app.actor(r), "site.save", q.Name)
	writeJSON(w, 200, map[string]string{"id": id})
}

func (app *App) handleSiteDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := app.store.Update(func(d *Data) error {
		for i, s := range d.Sites {
			if s.ID == id {
				d.Sites = append(d.Sites[:i], d.Sites[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("not found")
	})
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	app.rt.mu.Lock()
	delete(app.rt.sites, id)
	app.rt.mu.Unlock()
	app.hub.pushConfigAll()
	app.store.Audit(clientIP(r), app.actor(r), "site.delete", id)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

var hostRe = regexp.MustCompile(`^[a-zA-Z0-9.\-:]{1,253}$`)
var colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func (app *App) handlePingTargets(w http.ResponseWriter, r *http.Request) {
	var q []PingTarget
	if !readJSON(w, r, 16<<10, &q) {
		return
	}
	if len(q) > proto.MaxPingTargets {
		writeErr(w, 400, "最多 16 个目标")
		return
	}
	seen := map[string]bool{}
	for i := range q {
		t := &q[i]
		t.Name, t.Host = clip(t.Name, 24), strings.TrimSpace(t.Host)
		if !validID(t.ID) || seen[t.ID] || t.Name == "" || !hostRe.MatchString(t.Host) || t.Port < 1 || t.Port > 65535 {
			writeErr(w, 400, fmt.Sprintf("第 %d 个目标无效（ID 只能用小写字母数字，主机名/端口需有效）", i+1))
			return
		}
		if !colorRe.MatchString(t.Color) {
			t.Color = "#64748b"
		}
		seen[t.ID] = true
	}
	_ = app.store.Update(func(d *Data) error { d.PingTargets = q; return nil })
	app.hub.pushConfigAll()
	app.store.Audit(clientIP(r), app.actor(r), "ping_targets.save", fmt.Sprintf("%d targets", len(q)))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (app *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Title           string `json:"title"`
		TerminalEnabled bool   `json:"terminal_enabled"`
		PingIntervalS   int    `json:"ping_interval_s"`
	}
	if !readJSON(w, r, 4<<10, &q) {
		return
	}
	q.Title = clip(q.Title, 48)
	if q.Title == "" {
		q.Title = "Argus"
	}
	if q.PingIntervalS < 30 || q.PingIntervalS > 3600 {
		q.PingIntervalS = 60
	}
	var prevTerm bool
	_ = app.store.Update(func(d *Data) error {
		prevTerm = d.Settings.TerminalEnabled
		d.Settings.Title, d.Settings.TerminalEnabled, d.Settings.PingIntervalS = q.Title, q.TerminalEnabled, q.PingIntervalS
		return nil
	})
	app.hub.pushConfigAll()
	if prevTerm != q.TerminalEnabled {
		app.store.Audit(clientIP(r), app.actor(r), "terminal.global", fmt.Sprintf("enabled=%v", q.TerminalEnabled))
		state := "关闭"
		if q.TerminalEnabled {
			state = "开启"
		}
		app.alerts.notify("", fmt.Sprintf("🛡 管理员 <b>%s</b> %s了全局网页终端", esc(app.actor(r)), state), 0)
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (app *App) handleAlerts(w http.ResponseWriter, r *http.Request) {
	var q AlertCfg
	if !readJSON(w, r, 8<<10, &q) {
		return
	}
	q.TelegramToken, q.TelegramChat = strings.TrimSpace(q.TelegramToken), clip(q.TelegramChat, 64)
	if q.TelegramToken != "" && !strings.HasPrefix(q.TelegramToken, "••") && !regexp.MustCompile(`^\d{5,15}:[A-Za-z0-9_-]{30,50}$`).MatchString(q.TelegramToken) {
		writeErr(w, 400, "Telegram Bot Token 格式不正确")
		return
	}
	if q.TelegramChat != "" && !regexp.MustCompile(`^(-?\d{1,20}|@[A-Za-z0-9_]{5,32})$`).MatchString(q.TelegramChat) {
		writeErr(w, 400, "Chat ID 格式不正确")
		return
	}
	if q.DigestHour < -1 || q.DigestHour > 23 {
		q.DigestHour = -1
	}
	_ = app.store.Update(func(d *Data) error {
		if strings.HasPrefix(q.TelegramToken, "••") { // unchanged masked value
			q.TelegramToken = d.Alerts.TelegramToken
		}
		d.Alerts = q
		return nil
	})
	app.store.Audit(clientIP(r), app.actor(r), "alerts.save", "")
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (app *App) handleAlertTest(w http.ResponseWriter, r *http.Request) {
	var token, chat, title string
	app.store.View(func(d *Data) { token, chat, title = d.Alerts.TelegramToken, d.Alerts.TelegramChat, d.Settings.Title })
	if err := app.alerts.sendTelegram(r.Context(), token, chat, fmt.Sprintf("<b>[%s]</b>\n✅ 测试消息：Telegram 告警配置成功", esc(title))); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (app *App) handleAudit(w http.ResponseWriter, r *http.Request) {
	var out []AuditEntry
	app.store.View(func(d *Data) {
		n := len(d.Audit)
		for i := n - 1; i >= 0 && i >= n-300; i-- {
			out = append(out, d.Audit[i])
		}
	})
	writeJSON(w, 200, out)
}
