package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

func esc(s string) string { return html.EscapeString(s) }

type Alerts struct {
	app      *App
	q        chan string
	mu       sync.Mutex
	cooldown map[string]time.Time
	active   map[string]bool // currently firing threshold alerts (for recovery messages)
	lastDay  map[string]string
	httpc    *http.Client
}

func newAlerts(app *App) *Alerts {
	a := &Alerts{app: app, q: make(chan string, 200), cooldown: map[string]time.Time{}, active: map[string]bool{},
		lastDay: map[string]string{}, httpc: &http.Client{Timeout: 15 * time.Second}}
	go a.sender()
	return a
}

// notify queues a Telegram message. key+cooldown deduplicate repeated alerts.
func (a *Alerts) notify(key, msg string, cooldown time.Duration) {
	var enabled bool
	a.app.store.View(func(d *Data) {
		enabled = d.Alerts.Enabled && d.Alerts.TelegramToken != "" && d.Alerts.TelegramChat != ""
	})
	if !enabled {
		return
	}
	if key != "" {
		a.mu.Lock()
		if t, ok := a.cooldown[key]; ok && time.Now().Before(t) {
			a.mu.Unlock()
			return
		}
		a.cooldown[key] = time.Now().Add(cooldown)
		a.mu.Unlock()
	}
	select {
	case a.q <- msg:
	default:
		log.Printf("telegram queue full, dropping message")
	}
}

func (a *Alerts) sender() {
	for msg := range a.q {
		var token, chat, title string
		a.app.store.View(func(d *Data) { token, chat, title = d.Alerts.TelegramToken, d.Alerts.TelegramChat, d.Settings.Title })
		text := fmt.Sprintf("<b>[%s]</b>\n%s", esc(title), msg)
		for attempt := 0; attempt < 3; attempt++ {
			if err := a.sendTelegram(context.Background(), token, chat, text); err == nil {
				break
			} else {
				log.Printf("telegram: %v", err)
				time.Sleep(time.Duration(5*(attempt+1)) * time.Second)
			}
		}
		time.Sleep(1100 * time.Millisecond) // stay well below Telegram's per-chat limit
	}
}

func (a *Alerts) sendTelegram(ctx context.Context, token, chat, text string) error {
	if token == "" || chat == "" {
		return fmt.Errorf("telegram not configured")
	}
	form := url.Values{"chat_id": {chat}, "text": {text}, "parse_mode": {"HTML"}, "disable_web_page_preview": {"true"}}
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.telegram.org/bot"+url.PathEscape(token)+"/sendMessage", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.httpc.Do(req)
	if err != nil {
		return fmt.Errorf("request failed") // never log the URL: it contains the bot token
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&r)
	if !r.OK {
		return fmt.Errorf("telegram error: %s", r.Description)
	}
	return nil
}

func (a *Alerts) serverName(id string) string {
	name := id
	a.app.store.View(func(d *Data) {
		if s := d.server(id); s != nil {
			name = s.Name
		}
	})
	return name
}

// serverOnline is called when an agent connects.
func (a *Alerts) serverOnline(id string, wasOnline bool) {
	a.mu.Lock()
	wasDown := a.active["offline:"+id]
	delete(a.active, "offline:"+id)
	a.mu.Unlock()
	if wasDown {
		a.notify("", fmt.Sprintf("✅ <b>%s</b> 已恢复在线", esc(a.serverName(id))), 0)
	}
}

func (a *Alerts) fire(key, msg string) {
	a.mu.Lock()
	already := a.active[key]
	a.active[key] = true
	a.mu.Unlock()
	if !already {
		a.notify(key, msg, 30*time.Minute)
	}
}

func (a *Alerts) resolve(key, msg string) {
	a.mu.Lock()
	was := a.active[key]
	delete(a.active, key)
	a.mu.Unlock()
	if was && msg != "" {
		a.notify("", msg, 0)
	}
}

// loop evaluates all rules every 30 seconds.
func (a *Alerts) loop() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for range t.C {
		a.evaluate()
	}
}

type srvSnap struct {
	id, name   string
	online     bool
	lastSeen   time.Time
	cpu5, mem5 float64
	disk       float64
	loss       map[string]float64
	billing    Billing
	everSeen   bool
}

func (a *Alerts) evaluate() {
	var cfg AlertCfg
	var servers []ServerCfg
	var targets []PingTarget
	var sites []Site
	a.app.store.View(func(d *Data) {
		cfg = d.Alerts
		for _, s := range d.Servers {
			servers = append(servers, *s)
		}
		targets = append(targets, d.PingTargets...)
		for _, s := range d.Sites {
			sites = append(sites, *s)
		}
	})
	now := time.Now()
	offAfter := time.Duration(cfg.OfflineAfterS) * time.Second
	if offAfter < 30*time.Second {
		offAfter = 120 * time.Second
	}

	// --- servers: collect snapshot under the runtime lock, alert outside of it
	var snaps []srvSnap
	rt := a.app.rt
	rt.mu.Lock()
	for _, s := range servers {
		l := rt.srv[s.ID]
		sn := srvSnap{id: s.ID, name: s.Name, billing: s.Billing, loss: map[string]float64{}}
		if l != nil {
			sn.everSeen = !l.LastSeen.IsZero()
			sn.lastSeen = l.LastSeen
			if l.Online && now.Sub(l.LastSeen) > offAfter {
				l.Online, l.Since = false, now
				if l.conn != nil {
					l.conn.stop()
				}
			}
			sn.online = l.Online
			if n := len(l.Stats.Buf); n >= 5 {
				var c, m float64
				for _, p := range l.Stats.Buf[n-5:] {
					c += p.CPU
					m += p.Mem
				}
				sn.cpu5, sn.mem5 = c/5, m/5
			}
			sn.disk = pct(l.State.DiskUsed, l.State.DiskTotal)
			for id, rg := range l.Ping { // average loss over the last 10 minutes
				if n := len(rg.Buf); n >= 5 {
					var s float64
					k := 0
					for _, p := range rg.Buf[max(0, n-10):] {
						s += p.Loss
						k++
					}
					sn.loss[id] = s / float64(k)
				}
			}
		}
		snaps = append(snaps, sn)
	}
	rt.mu.Unlock()

	tname := map[string]string{}
	for _, t := range targets {
		tname[t.ID] = t.Name
	}
	for _, sn := range snaps {
		n := esc(sn.name)
		if sn.everSeen && !sn.online {
			a.fire("offline:"+sn.id, fmt.Sprintf("🔴 <b>%s</b> 离线（最后在线 %s）", n, sn.lastSeen.Format("01-02 15:04:05")))
		}
		if !sn.online {
			continue
		}
		if cfg.CPUPct > 0 && sn.cpu5 > cfg.CPUPct {
			a.fire("cpu:"+sn.id, fmt.Sprintf("🔥 <b>%s</b> CPU 5 分钟平均 %.0f%%（阈值 %.0f%%）", n, sn.cpu5, cfg.CPUPct))
		} else if sn.cpu5 < cfg.CPUPct-10 {
			a.resolve("cpu:"+sn.id, fmt.Sprintf("✅ <b>%s</b> CPU 已恢复（%.0f%%）", n, sn.cpu5))
		}
		if cfg.MemPct > 0 && sn.mem5 > cfg.MemPct {
			a.fire("mem:"+sn.id, fmt.Sprintf("🧠 <b>%s</b> 内存使用 %.0f%%（阈值 %.0f%%）", n, sn.mem5, cfg.MemPct))
		} else if sn.mem5 < cfg.MemPct-5 {
			a.resolve("mem:"+sn.id, fmt.Sprintf("✅ <b>%s</b> 内存已恢复（%.0f%%）", n, sn.mem5))
		}
		if cfg.DiskPct > 0 && sn.disk > cfg.DiskPct {
			a.fire("disk:"+sn.id, fmt.Sprintf("💾 <b>%s</b> 硬盘使用 %.0f%%（阈值 %.0f%%）", n, sn.disk, cfg.DiskPct))
		} else if sn.disk < cfg.DiskPct-3 {
			a.resolve("disk:"+sn.id, fmt.Sprintf("✅ <b>%s</b> 硬盘已恢复（%.0f%%）", n, sn.disk))
		}
		for tid, loss := range sn.loss {
			if tname[tid] == "" {
				continue
			}
			k := "loss:" + sn.id + ":" + tid
			if cfg.PingLossPct > 0 && loss*100 >= cfg.PingLossPct {
				a.fire(k, fmt.Sprintf("📉 <b>%s</b> → %s 丢包 %.0f%%（10 分钟平均）", n, esc(tname[tid]), loss*100))
			} else if loss*100 < cfg.PingLossPct/2 {
				a.resolve(k, fmt.Sprintf("✅ <b>%s</b> → %s 丢包已恢复（%.0f%%）", n, esc(tname[tid]), loss*100))
			}
		}
		// subscription expiry (once per day)
		if end, ok := nextBillingEnd(sn.billing, now); ok && cfg.BillingDays > 0 && sn.billing.Cycle != "free" {
			days := int(time.Until(end).Hours() / 24)
			if days >= 0 && days <= cfg.BillingDays {
				a.daily("bill:"+sn.id, fmt.Sprintf("💳 <b>%s</b> 将在 %d 天后到期（%s，%s）", n, days, end.Format("2006-01-02"), esc(sn.billing.Amount)))
			}
		}
	}

	// --- websites
	a.evaluateSites(cfg, sites, now)

	// --- daily digest
	if cfg.DigestHour >= 0 && cfg.DigestHour < 24 && now.Hour() == cfg.DigestHour {
		a.daily("digest", a.digest(snaps, sites))
	}
}

// daily sends a message at most once per calendar day per key.
func (a *Alerts) daily(key, msg string) {
	day := time.Now().Format("2006-01-02")
	a.mu.Lock()
	if a.lastDay[key] == day {
		a.mu.Unlock()
		return
	}
	a.lastDay[key] = day
	a.mu.Unlock()
	a.notify("", msg, 0)
}

func (a *Alerts) evaluateSites(cfg AlertCfg, sites []Site, now time.Time) {
	rt := a.app.rt
	type ev struct {
		key, fire, resolve string
	}
	var events []ev
	rt.mu.Lock()
	for _, s := range sites {
		sl := rt.site(s.ID)
		iv := s.IntervalS
		if iv < 30 {
			iv = 60
		}
		fresh := time.Duration(iv*3) * time.Second
		ok, total := 0, 0
		var ms float64
		var errs []string
		minCert := -1
		for probe, r := range sl.Results {
			if now.Sub(time.Unix(r.At, 0)) > fresh {
				continue
			}
			if len(s.Probes) > 0 && !contains(s.Probes, probe) {
				continue
			}
			total++
			if r.OK {
				ok++
				ms += r.Ms
			} else if r.Err != "" {
				errs = append(errs, r.Err)
			}
			if r.CertDays >= 0 && (minCert < 0 || r.CertDays < minCert) {
				minCert = r.CertDays
			}
		}
		if !s.Enabled || total == 0 {
			if sl.Status != "unknown" {
				sl.Status, sl.Since = "unknown", now
			}
			continue
		}
		up := ok*2 >= total // majority of probes must succeed
		// 1-minute history aggregation
		min := now.Unix() / 60 * 60
		if sl.accMin != 0 && min != sl.accMin && sl.accN > 0 {
			sl.Hist.add(SitePoint{T: sl.accMin, OK: round2(sl.accOK / float64(sl.accN)), Ms: round2(sl.accMs / float64(sl.accN))})
			sl.accOK, sl.accMs, sl.accN = 0, 0, 0
		}
		sl.accMin = min
		sl.accOK += float64(ok) / float64(total)
		if ok > 0 {
			sl.accMs += ms / float64(ok)
		}
		sl.accN++
		day := now.Format("2006-01-02")
		dc := sl.Daily[day]
		dc[1]++
		if up {
			dc[0]++
		}
		sl.Daily[day] = dc
		if len(sl.Daily) > 35 {
			keys := make([]string, 0, len(sl.Daily))
			for k := range sl.Daily {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys[:len(keys)-35] {
				delete(sl.Daily, k)
			}
		}

		name := esc(s.Name)
		if up {
			sl.Fails = 0
			if sl.Status != "up" {
				prev := sl.Status
				sl.Status, sl.Since = "up", now
				if prev == "down" {
					events = append(events, ev{key: "site:" + s.ID, resolve: fmt.Sprintf("✅ 网站 <b>%s</b> 已恢复（%d/%d 个探测点正常）", name, ok, total)})
				}
			}
		} else {
			sl.Fails++
			need := cfg.SiteFailures
			if need < 1 {
				need = 3
			}
			if sl.Fails >= need && sl.Status != "down" {
				sl.Status, sl.Since = "down", now
				reason := ""
				if len(errs) > 0 {
					reason = "：" + esc(errs[0])
				}
				events = append(events, ev{key: "site:" + s.ID, fire: fmt.Sprintf("🔴 网站 <b>%s</b> 不可用（%d/%d 个探测点失败%s）\n%s", name, total-ok, total, reason, esc(s.URL))})
			}
		}
		if cfg.CertDays > 0 && minCert >= 0 && minCert <= cfg.CertDays {
			events = append(events, ev{key: "cert:" + s.ID, fire: fmt.Sprintf("🔒 网站 <b>%s</b> 的 TLS 证书将在 %d 天后过期", name, minCert)})
		}
	}
	rt.mu.Unlock()
	for _, e := range events {
		switch {
		case strings.HasPrefix(e.key, "cert:"):
			a.daily(e.key, e.fire)
		case e.fire != "":
			a.fire(e.key, e.fire)
		default:
			a.resolve(e.key, e.resolve)
		}
	}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func (a *Alerts) digest(snaps []srvSnap, sites []Site) string {
	on, off := 0, 0
	var offNames []string
	for _, s := range snaps {
		if !s.everSeen {
			continue
		}
		if s.online {
			on++
		} else {
			off++
			offNames = append(offNames, esc(s.name))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📊 每日摘要 %s\n机器：%d 在线 / %d 离线", time.Now().Format("2006-01-02"), on, off)
	if len(offNames) > 0 {
		fmt.Fprintf(&b, "（%s）", strings.Join(offNames, "、"))
	}
	a.app.rt.mu.RLock()
	var down []string
	for _, s := range sites {
		if sl := a.app.rt.sites[s.ID]; sl != nil && sl.Status == "down" {
			down = append(down, esc(s.Name))
		}
	}
	a.app.rt.mu.RUnlock()
	fmt.Fprintf(&b, "\n网站：%d 个监控，%d 个异常", len(sites), len(down))
	if len(down) > 0 {
		fmt.Fprintf(&b, "（%s）", strings.Join(down, "、"))
	}
	return b.String()
}
