package main

// IP geolocation: servers are placed on the globe from the public address their
// agent connects from, looked up in a local MaxMind-format (.mmdb) city database.
// Lookups never leave this host. By default the free DB-IP "IP to City Lite"
// database (CC BY 4.0, https://db-ip.com) is downloaded into the data directory
// and refreshed monthly.

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

const (
	geoFile       = "dbip-city-lite.mmdb"
	geoMaxAge     = 35 * 24 * time.Hour
	geoMaxDownGz  = 256 << 20 // compressed
	geoMaxDownRaw = 768 << 20 // uncompressed
)

type GeoDB struct {
	mu   sync.RWMutex
	db   *maxminddb.Reader
	path string
	auto bool // download + refresh the DB-IP database ourselves
	mod  time.Time
}

type geoResult struct {
	Country string // ISO 3166-1 alpha-2, lower case
	City    string
	Lat     float64
	Lon     float64
}

// newGeo: setting is "auto" (default), "off", or a path to an existing .mmdb file
// (DB-IP City or MaxMind GeoLite2-City), which is then used as-is.
func newGeo(dataDir, setting string) *GeoDB {
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case "off", "none", "false", "0":
		log.Printf("geoip: disabled; set server locations by hand")
		return &GeoDB{}
	case "", "auto":
		return &GeoDB{path: filepath.Join(dataDir, geoFile), auto: true}
	default:
		return &GeoDB{path: setting}
	}
}

func (g *GeoDB) enabled() bool { return g.path != "" }

// start opens the database, downloading it first when needed; onReady runs after
// each successful (re)load so callers can relocate servers.
func (g *GeoDB) start(onReady func()) {
	if !g.enabled() {
		return
	}
	go func() {
		for {
			if g.auto && g.stale() {
				if err := g.download(); err != nil {
					log.Printf("geoip: download failed: %v", err)
				}
			}
			if err := g.reload(); err != nil {
				log.Printf("geoip: %v", err)
			} else if onReady != nil {
				onReady()
			}
			if !g.auto {
				return
			}
			time.Sleep(24 * time.Hour)
		}
	}()
}

func (g *GeoDB) stale() bool {
	fi, err := os.Stat(g.path)
	return err != nil || time.Since(fi.ModTime()) > geoMaxAge
}

func (g *GeoDB) reload() error {
	fi, err := os.Stat(g.path)
	if err != nil {
		return fmt.Errorf("no database at %s", g.path)
	}
	g.mu.RLock()
	same := g.db != nil && fi.ModTime().Equal(g.mod)
	g.mu.RUnlock()
	if same {
		return nil
	}
	db, err := maxminddb.Open(g.path)
	if err != nil {
		return fmt.Errorf("open %s: %w", g.path, err)
	}
	g.mu.Lock()
	old := g.db
	g.db, g.mod = db, fi.ModTime()
	g.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	log.Printf("geoip: loaded %s (%s, built %s)", g.path, db.Metadata.DatabaseType,
		time.Unix(int64(db.Metadata.BuildEpoch), 0).UTC().Format("2006-01-02"))
	return nil
}

// download fetches this month's DB-IP City Lite database (or last month's, early
// in the month), checks that it opens, then atomically replaces the old file.
func (g *GeoDB) download() error {
	now := time.Now().UTC()
	var lastErr error
	for _, m := range []time.Time{now, now.AddDate(0, -1, 0)} {
		u := fmt.Sprintf("https://download.db-ip.com/free/dbip-city-lite-%s.mmdb.gz", m.Format("2006-01"))
		if lastErr = g.fetch(u); lastErr == nil {
			return nil
		}
	}
	return lastErr
}

func (g *GeoDB) fetch(u string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "argus-server")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	zr, err := gzip.NewReader(io.LimitReader(resp.Body, geoMaxDownGz))
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(g.path), ".geo-*.mmdb")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(zr, geoMaxDownRaw+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > geoMaxDownRaw {
		return fmt.Errorf("database larger than %d MB", geoMaxDownRaw>>20)
	}
	db, err := maxminddb.Open(tmp.Name())
	if err != nil {
		return fmt.Errorf("downloaded file is not a valid database: %w", err)
	}
	ok := strings.Contains(strings.ToLower(db.Metadata.DatabaseType), "city")
	_ = db.Close()
	if !ok {
		return fmt.Errorf("downloaded database is not a city database")
	}
	_ = os.Chmod(tmp.Name(), 0o644)
	if err := os.Rename(tmp.Name(), g.path); err != nil {
		return err
	}
	log.Printf("geoip: downloaded %s (%d MB)", u, n>>20)
	return nil
}

var errNoChange = errors.New("no change")

var cityParen = regexp.MustCompile(`\s*\(.*\)\s*$`)

// lookup returns the location of a public address; private, loopback and
// unknown addresses return ok=false.
func (g *GeoDB) lookup(ip string) (geoResult, bool) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return geoResult{}, false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return geoResult{}, false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.db == nil {
		return geoResult{}, false
	}
	var rec struct {
		City struct {
			Names map[string]string `maxminddb:"names"`
		} `maxminddb:"city"`
		Country struct {
			ISOCode string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
		Location struct {
			Lat float64 `maxminddb:"latitude"`
			Lon float64 `maxminddb:"longitude"`
		} `maxminddb:"location"`
	}
	if err := g.db.Lookup(addr).Decode(&rec); err != nil || len(rec.Country.ISOCode) != 2 {
		return geoResult{}, false
	}
	city := rec.City.Names["zh-CN"]
	if city == "" {
		city = rec.City.Names["en"]
	}
	return geoResult{
		Country: strings.ToLower(rec.Country.ISOCode),
		City:    clip(cityParen.ReplaceAllString(city, ""), 64),
		Lat:     rec.Location.Lat,
		Lon:     rec.Location.Lon,
	}, true
}

// locate updates a server's location from ip unless it was set by hand.
func (app *App) locate(serverID, ip string) {
	r, ok := app.geo.lookup(ip)
	if !ok {
		return
	}
	err := app.store.Update(func(d *Data) error {
		s := d.server(serverID)
		if s == nil || s.GeoManual {
			return errNoChange
		}
		if s.CountryCode == r.Country && s.Location == r.City && s.Lat == r.Lat && s.Lon == r.Lon {
			return errNoChange
		}
		s.CountryCode, s.Location, s.Lat, s.Lon = r.Country, r.City, r.Lat, r.Lon
		return nil
	})
	if err == nil {
		log.Printf("geoip: server %s located in %s/%s", serverID, r.Country, r.City)
	}
}

// relocateAll re-places every connected server, e.g. after the database loads.
func (app *App) relocateAll() {
	app.rt.mu.RLock()
	ips := map[string]string{}
	for id, l := range app.rt.srv {
		if l.IP != "" {
			ips[id] = l.IP
		}
	}
	app.rt.mu.RUnlock()
	for id, ip := range ips {
		app.locate(id, ip)
	}
}
