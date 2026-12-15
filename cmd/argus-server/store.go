package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Billing struct {
	Start     string `json:"start"`  // YYYY-MM-DD
	End       string `json:"end"`    // YYYY-MM-DD, next expiry
	Cycle     string `json:"cycle"`  // month|quarter|halfyear|year|2year|3year|once|free
	Amount    string `json:"amount"` // free text, e.g. "€9.9"
	AutoRenew bool   `json:"auto_renew"`
}

type ServerCfg struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Tag             string    `json:"tag"`
	Order           int       `json:"order"`
	Hidden          bool      `json:"hidden"` // hidden from guests
	Location        string    `json:"location"`
	CountryCode     string    `json:"country"`
	Lat             float64   `json:"lat"`
	Lon             float64   `json:"lon"`
	GeoManual       bool      `json:"geo_manual"` // location typed in by hand; skip IP geolocation
	Bandwidth       string    `json:"bandwidth"`  // free text, e.g. "1Gbps"
	TrafficLimitGB  float64   `json:"traffic_gb"`
	TrafficResetDay int       `json:"traffic_reset_day"` // 1-31; 0 = billing day (1st for free servers)
	TrafficMode     string    `json:"traffic_mode"`      // sum (default) | out | in | max
	Billing         Billing   `json:"billing"`
	TerminalEnabled bool      `json:"terminal_enabled"` // per-server web switch
	SecretHash      string    `json:"secret_hash,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

type Site struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Method    string   `json:"method"`
	IntervalS int      `json:"interval_s"`
	TimeoutS  int      `json:"timeout_s"`
	ExpectMin int      `json:"expect_min"`
	ExpectMax int      `json:"expect_max"`
	Keyword   string   `json:"keyword"`
	Probes    []string `json:"probes"` // server ids; empty = every server
	Enabled   bool     `json:"enabled"`
	Public    bool     `json:"public"`
	Order     int      `json:"order"`
}

type PingTarget struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Host  string `json:"host"`
	Port  int    `json:"port"`
	Color string `json:"color"`
}

type AlertCfg struct {
	Enabled       bool    `json:"enabled"`
	TelegramToken string  `json:"telegram_token"`
	TelegramChat  string  `json:"telegram_chat"`
	OfflineAfterS int     `json:"offline_after_s"`
	CPUPct        float64 `json:"cpu_pct"`
	MemPct        float64 `json:"mem_pct"`
	DiskPct       float64 `json:"disk_pct"`
	PingLossPct   float64 `json:"ping_loss_pct"`
	SiteFailures  int     `json:"site_failures"`
	CertDays      int     `json:"cert_days"`
	BillingDays   int     `json:"billing_days"`
	DigestHour    int     `json:"digest_hour"` // -1 = off
	NotifyLogin   bool    `json:"notify_login"`
	NotifyTerm    bool    `json:"notify_terminal"`
}

type Settings struct {
	Title              string `json:"title"`
	PublicURL          string `json:"public_url"`
	GitHubClientID     string `json:"github_client_id"`
	GitHubClientSecret string `json:"github_client_secret"`
	AdminGitHubID      int64  `json:"admin_github_id"`
	AdminLogin         string `json:"admin_login"`
	TerminalEnabled    bool   `json:"terminal_enabled"` // global switch
	PingIntervalS      int    `json:"ping_interval_s"`
}

type Enrollment struct {
	TokenHash string    `json:"token_hash"`
	ServerID  string    `json:"server_id"`
	Expires   time.Time `json:"expires"`
}

type AuditEntry struct {
	At     time.Time `json:"at"`
	IP     string    `json:"ip"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail"`
}

type Data struct {
	Settings    Settings     `json:"settings"`
	Servers     []*ServerCfg `json:"servers"`
	Sites       []*Site      `json:"sites"`
	PingTargets []PingTarget `json:"ping_targets"`
	Alerts      AlertCfg     `json:"alerts"`
	Enrollments []Enrollment `json:"enrollments"`
	Audit       []AuditEntry `json:"audit"`
}

// Store guards the persistent configuration. All mutations go through Update.
type Store struct {
	mu     sync.RWMutex
	path   string
	d      Data
	onSave func() // called after every successful save (HA replication)
}

func (s *Store) setOnSave(f func()) { s.mu.Lock(); s.onSave = f; s.mu.Unlock() }

func defaultData() Data {
	return Data{
		Settings: Settings{Title: "Argus", PingIntervalS: 60},
		PingTargets: []PingTarget{
			{ID: "ct", Name: "电信", Host: "gd-ct-v4.ip.zstaticcdn.com", Port: 80, Color: "#3b82f6"},
			{ID: "cu", Name: "联通", Host: "gd-cu-v4.ip.zstaticcdn.com", Port: 80, Color: "#f59e0b"},
			{ID: "cm", Name: "移动", Host: "gd-cm-v4.ip.zstaticcdn.com", Port: 80, Color: "#10b981"},
			{ID: "dtag", Name: "Telekom", Host: "194.25.0.60", Port: 53, Color: "#e20074"},
		},
		Alerts: AlertCfg{
			OfflineAfterS: 120, CPUPct: 90, MemPct: 90, DiskPct: 90, PingLossPct: 50,
			SiteFailures: 3, CertDays: 10, BillingDays: 7, DigestHour: 9,
			NotifyLogin: true, NotifyTerm: true,
		},
	}
}

func openStore(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, "data.json"), d: defaultData()}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, s.saveLocked()
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.d); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(&s.d, "", " ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	if s.onSave != nil {
		s.onSave()
	}
	return nil
}

// View runs f with a read lock. f must not retain references.
func (s *Store) View(f func(d *Data)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f(&s.d)
}

// Update runs f with the write lock and persists if f returns nil.
func (s *Store) Update(f func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := f(&s.d); err != nil {
		return err
	}
	return s.saveLocked()
}

func (s *Store) Audit(ip, actor, action, detail string) {
	_ = s.Update(func(d *Data) error {
		d.Audit = append(d.Audit, AuditEntry{At: time.Now(), IP: ip, Actor: actor, Action: action, Detail: detail})
		if len(d.Audit) > 1000 {
			d.Audit = d.Audit[len(d.Audit)-1000:]
		}
		return nil
	})
}

func (d *Data) server(id string) *ServerCfg {
	for _, s := range d.Servers {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func (d *Data) site(id string) *Site {
	for _, s := range d.Sites {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// nextBillingEnd rolls an auto-renewing expiry date forward past now.
func nextBillingEnd(b Billing, now time.Time) (time.Time, bool) {
	end, err := time.ParseInLocation("2006-01-02", b.End, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	if !b.AutoRenew {
		return end, true
	}
	months := map[string]int{"month": 1, "quarter": 3, "halfyear": 6, "year": 12, "2year": 24, "3year": 36}[b.Cycle]
	if months == 0 {
		return end, true
	}
	for i := 0; i < 1000 && end.Before(now); i++ {
		end = end.AddDate(0, months, 0)
	}
	return end, true
}
