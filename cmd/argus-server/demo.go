package main

// Demo mode (--demo / ARGUS_DEMO=1): seeds fictional servers and websites and
// feeds them synthetic metrics, so the dashboard can be previewed (and
// screenshotted) without real agents. Never enable it on a production instance.

import (
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"argus/internal/proto"
)

type demoServer struct {
	name, tag, loc, cc string
	lat, lon           float64
	cores              int
	memGB, diskGB      float64
	os, virt, cpu      string
	baseCPU            float64
	cycle, amount      string
	offline            bool
}

var demoServers = []demoServer{
	{"tokyo-01", "Asia", "Tokyo", "jp", 35.68, 139.69, 4, 8, 80, "Debian 12", "kvm", "AMD EPYC 7763", 18, "month", "$6", false},
	{"hk-edge", "Asia", "Hong Kong", "hk", 22.32, 114.17, 2, 2, 40, "Ubuntu 24.04", "kvm", "Intel Xeon Gold 6148", 9, "month", "$4.5", false},
	{"sg-relay", "Asia", "Singapore", "sg", 1.35, 103.82, 2, 4, 60, "Debian 12", "kvm", "AMD EPYC 7B13", 12, "quarter", "$15", false},
	{"fra-core", "Europe", "Frankfurt", "de", 50.11, 8.68, 8, 16, 320, "Debian 12", "kvm", "AMD EPYC 9634", 34, "year", "€96", false},
	{"ams-storage", "Europe", "Amsterdam", "nl", 52.37, 4.90, 4, 8, 2000, "DSM 7.2", "kvm", "Intel Xeon E5-2697 v4", 7, "month", "€12", false},
	{"lon-web", "Europe", "London", "gb", 51.51, -0.13, 2, 4, 80, "Alpine 3.20", "kvm", "Intel Xeon Platinum 8358", 22, "month", "£5", false},
	{"lax-gpu", "America", "Los Angeles", "us", 34.05, -118.24, 16, 64, 1000, "Ubuntu 24.04", "dedicated", "AMD Ryzen 9 7950X", 46, "month", "$89", false},
	{"nyc-backup", "America", "New York", "us", 40.71, -74.01, 1, 1, 500, "Debian 11", "openvz", "Intel Xeon E3-1230 v3", 3, "year", "$18", false},
	{"syd-test", "Oceania", "Sydney", "au", -33.87, 151.21, 1, 1, 20, "Debian 12", "kvm", "AMD EPYC 7551", 5, "free", "", true},
}

var demoSites = []struct{ name, url string }{
	{"Homepage", "https://example.com"},
	{"API", "https://api.example.org/health"},
	{"Blog", "https://blog.example.net"},
}

// demo latency in ms from a location to the default probe targets (ct, cu, cm, dtag)
func demoBaseMs(cc string) [4]float64 {
	switch cc {
	case "hk":
		return [4]float64{38, 24, 12, 190}
	case "jp":
		return [4]float64{62, 48, 70, 230}
	case "sg":
		return [4]float64{88, 70, 64, 165}
	case "de", "nl", "gb":
		return [4]float64{185, 210, 230, 9}
	case "au":
		return [4]float64{150, 170, 160, 280}
	default:
		return [4]float64{150, 165, 190, 95}
	}
}

func (app *App) startDemo() {
	now := time.Now()
	_ = app.store.Update(func(d *Data) error {
		if len(d.Servers) > 0 {
			return nil
		}
		d.Settings.Title = "Argus Demo"
		for i, s := range demoServers {
			end := now.AddDate(0, 0, 5+i*11).Format("2006-01-02")
			d.Servers = append(d.Servers, &ServerCfg{
				ID: randHex(6), Name: s.name, Tag: s.tag, Order: i, Location: s.loc, CountryCode: s.cc,
				Lat: s.lat, Lon: s.lon, Bandwidth: "1Gbps", TrafficLimitGB: float64(1000 * (1 + i%3)),
				Billing:   Billing{Start: now.AddDate(-1, 0, 0).Format("2006-01-02"), End: end, Cycle: s.cycle, Amount: s.amount, AutoRenew: s.cycle != "free"},
				CreatedAt: now,
			})
		}
		for i, s := range demoSites {
			d.Sites = append(d.Sites, &Site{ID: randHex(6), Name: s.name, URL: s.url, Method: "GET", IntervalS: 60, TimeoutS: 10,
				ExpectMin: 200, ExpectMax: 399, Enabled: true, Public: true, Order: i})
		}
		return nil
	})

	var servers []ServerCfg
	var sites []Site
	var targets []PingTarget
	app.store.View(func(d *Data) {
		for _, s := range d.Servers {
			servers = append(servers, *s)
		}
		for _, s := range d.Sites {
			sites = append(sites, *s)
		}
		targets = append(targets, d.PingTargets...)
	})
	spec := func(name string, i int) demoServer {
		for _, s := range demoServers {
			if s.name == name {
				return s
			}
		}
		return demoServers[i%len(demoServers)]
	}

	rt := app.rt
	rt.mu.Lock()
	minNow := now.Unix() / 60 * 60
	for i, s := range servers {
		sp := spec(s.Name, i)
		l := rt.live(s.ID)
		osID, osVer, _ := strings.Cut(sp.os, " ")
		l.Host = proto.HostInfo{Hostname: sp.name, OS: strings.ToLower(osID), OSVersion: osVer, Kernel: "6.1.0-28-amd64", Arch: "x86_64",
			CPUModel: sp.cpu, CPUCores: sp.cores, Virtualization: sp.virt, MemTotal: uint64(sp.memGB * (1 << 30)),
			DiskTotal: uint64(sp.diskGB * (1 << 30)), BootTime: now.Add(-time.Duration(20+i*13) * 24 * time.Hour).Unix()}
		l.AgentVer, l.IP = proto.Version, "203.0.113."+strconv.Itoa(10+i) // RFC 5737 documentation range
		l.Stats = ring[StatPoint]{Max: histLen}
		if sp.offline {
			l.Online, l.LastSeen, l.Since = false, now.Add(-3*time.Hour), now.Add(-3*time.Hour)
			continue
		}
		l.Online, l.LastSeen, l.Since = true, now, now.Add(-time.Duration(20+i*13)*24*time.Hour)
		for k := histLen; k > 0; k-- {
			t := minNow - int64(k*60)
			st := demoState(sp, t)
			l.Stats.add(StatPoint{T: t, CPU: round2(st.CPU), Mem: round2(pct(st.MemUsed, l.Host.MemTotal)), Disk: round2(pct(st.DiskUsed, st.DiskTotal)),
				Rx: float64(st.NetRx), Tx: float64(st.NetTx), Load1: round2(st.Load1)})
		}
		base := demoBaseMs(sp.cc)
		for ti, pt := range targets {
			rg := &ring[PingPoint]{Max: pingHistLen}
			for k := pingHistLen; k > 0; k-- {
				t := minNow - int64(k*60)
				p := demoPing(base[ti%4], t)
				rg.add(PingPoint{T: t, Ms: round2(p.Ms), Loss: p.Loss})
			}
			l.Ping[pt.ID] = rg
		}
	}
	for si, s := range sites {
		sl := rt.site(s.ID)
		sl.Hist = ring[SitePoint]{Max: histLen}
		for k := histLen; k > 0; k-- {
			ok := 1.0
			if si == 2 && k%311 < 3 { // a few short incidents on one site
				ok = 0.5
			}
			sl.Hist.add(SitePoint{T: minNow - int64(k*60), OK: ok, Ms: round2(120 + 40*float64(si) + 25*rand.Float64())})
		}
		for d := 0; d < 30; d++ {
			day := now.AddDate(0, 0, -d).Format("2006-01-02")
			okN := 1440
			if si == 2 && d%9 == 4 {
				okN = 1420
			}
			sl.Daily[day] = [2]int{okN, 1440}
		}
	}
	rt.mu.Unlock()

	go func() {
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		n := 0
		for range tick.C {
			n++
			t := time.Now()
			rt.mu.Lock()
			for i, s := range servers {
				sp := spec(s.Name, i)
				if sp.offline {
					continue
				}
				l := rt.live(s.ID)
				l.Online, l.LastSeen = true, t
				st := demoState(sp, t.Unix())
				l.addState(st)
				pp := periodFor(resetDay(&s, t), t)
				days := t.Sub(pp.Start).Hours() / 24
				l.Traffic = Traffic{Period: pp.Start.Format("2006-01-02"), Since: pp.Start,
					Rx: uint64(float64(st.NetRx) * 2600 * days), Tx: uint64(float64(st.NetTx) * 2600 * days)} // ~3% average utilisation
				if n%20 == 1 {
					base := demoBaseMs(sp.cc)
					var rs []proto.PingResult
					for ti, pt := range targets {
						p := demoPing(base[ti%4], t.Unix())
						p.ID = pt.ID
						rs = append(rs, p)
					}
					l.addPing(rs)
				}
				for _, site := range sites {
					sl := rt.site(site.ID)
					sl.Results[s.ID] = proto.HTTPResult{ID: site.ID, OK: true, Code: 200, Ms: round2(90 + 30*rand.Float64() + float64(i*12)), CertDays: 64, At: t.Unix()}
				}
			}
			rt.mu.Unlock()
		}
	}()
}

func demoState(sp demoServer, t int64) proto.State {
	day := 2 * math.Pi * float64(t%86400) / 86400
	cpu := sp.baseCPU * (1 + 0.45*math.Sin(day+float64(len(sp.name)))) * (0.85 + 0.3*rand.Float64())
	cpu = math.Min(cpu, 99)
	memTotal := sp.memGB * (1 << 30)
	diskTotal := sp.diskGB * (1 << 30)
	rx := (2e5 + 4e6*sp.baseCPU/40) * (1 + 0.6*math.Sin(day+1)) * (0.7 + 0.6*rand.Float64())
	return proto.State{
		CPU: cpu, Load1: float64(sp.cores) * cpu / 100 * 1.2, Load5: float64(sp.cores) * cpu / 100, Load15: float64(sp.cores) * cpu / 110,
		MemUsed: uint64(memTotal * (0.32 + sp.baseCPU/120 + 0.03*math.Sin(day))), SwapUsed: 0,
		DiskUsed: uint64(diskTotal * (0.21 + float64(len(sp.name)%5)/10)), DiskTotal: uint64(diskTotal),
		NetRx: uint64(rx), NetTx: uint64(rx * 0.7), NetRxSum: uint64(rx * 86400 * 23), NetTxSum: uint64(rx * 0.7 * 86400 * 23),
		TCP: 40 + int(sp.baseCPU*6), UDP: 6, Procs: 90 + sp.cores*8, Uptime: 86400 * 23,
	}
}

func demoPing(base float64, t int64) proto.PingResult {
	evening := math.Max(0, math.Sin(2*math.Pi*float64((t+3600*4)%86400)/86400)) // a daily busy hour
	ms := base * (1 + 0.15*evening) * (0.985 + 0.03*rand.Float64())
	loss := 0.0
	if rand.Float64() < 0.002+0.01*evening {
		loss = 0.1
	}
	return proto.PingResult{Ms: ms, Loss: loss}
}
