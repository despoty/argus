// argus-server: dashboard + agent hub. Serves plain HTTP; a reverse proxy in front terminates TLS.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

	"argus/web"
)

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

type App struct {
	dataDir string
	distDir string
	store   *Store
	rt      *Runtime
	auth    *Auth
	hub     *Hub
	alerts  *Alerts
	geo     *GeoDB

	pubCache  cache
	histMu    sync.Mutex
	histCache map[string]*cache

	installMu  sync.Mutex
	installSHA map[string]string
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("argus ")
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		subcommand(os.Args[1], os.Args[2:])
		return
	}
	listen := flag.String("listen", env("ARGUS_LISTEN", "127.0.0.1:8650"), "listen address [ARGUS_LISTEN]")
	dataDir := flag.String("data", env("ARGUS_DATA", "/var/lib/argus"), "data directory [ARGUS_DATA]")
	distDir := flag.String("dist", env("ARGUS_DIST", "/opt/argus/dist"), "directory with agent binaries [ARGUS_DIST]")
	publicURL := flag.String("public-url", env("ARGUS_PUBLIC_URL", ""), "public https URL, e.g. https://status.example.com [ARGUS_PUBLIC_URL]")
	proxies := flag.String("trusted-proxies", env("ARGUS_TRUSTED_PROXIES", "127.0.0.1/8,::1/128"), "comma-separated CIDRs whose X-Real-IP / X-Forwarded-For is trusted [ARGUS_TRUSTED_PROXIES]")
	geoip := flag.String("geoip", env("ARGUS_GEOIP", "auto"), "server geolocation: auto (download DB-IP City Lite into the data dir, refreshed monthly), off, or a path to a .mmdb city database [ARGUS_GEOIP]")
	demo := flag.Bool("demo", env("ARGUS_DEMO", "") == "1", "fill the dashboard with fictional servers and synthetic data (preview only) [ARGUS_DEMO=1]")
	flag.Parse()

	if err := setTrustedProxies(*proxies); err != nil {
		log.Fatalf("--trusted-proxies: %v", err)
	}
	if *demo && *publicURL == "" {
		*publicURL = "https://demo.example.com"
	}
	u, err := url.Parse(*publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		log.Fatal("--public-url https://... is required")
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	if *demo && *geoip == "auto" {
		*geoip = "off" // demo servers carry their own coordinates
	}
	buildApp := func() *App {
		st, err := openStore(*dataDir)
		if err != nil {
			log.Fatalf("open store: %v", err)
		}
		_ = st.Update(func(d *Data) error { d.Settings.PublicURL = strings.TrimRight(*publicURL, "/"); return nil })
		app := newApp(*dataDir, *distDir, st)
		app.geo = newGeo(*dataDir, *geoip)
		app.geo.start(app.relocateAll)
		if env("ARGUS_CONTROL", "on") != "off" {
			app.serveControl(controlPath(*dataDir))
		}
		if *demo {
			log.Printf("DEMO MODE: fictional servers with synthetic data; do not use in production")
			app.startDemo()
		}
		go app.alerts.loop()
		go func() {
			for range time.Tick(10 * time.Minute) {
				if err := app.rt.save(*dataDir); err != nil {
					log.Printf("save history: %v", err)
				}
			}
		}()
		return app
	}

	var handler swapHandler
	var cur atomic.Pointer[App]
	haCfg, err := loadHAConfig()
	if err != nil {
		log.Fatalf("ha: %v", err)
	}
	var ha *haNode
	if haCfg == nil {
		app := buildApp()
		cur.Store(app)
		handler.set(securityHeaders(app.routes()))
	} else {
		if !haCfg.isPanel(haCfg.Node) {
			log.Fatalf("ha: %s is a witness here; run `argus-server witness` instead", haCfg.Node)
		}
		if *demo {
			log.Fatal("ha: demo mode cannot be combined with HA")
		}
		ha = newHANode(haCfg, *dataDir)
		handler.set(standbyHandler(haCfg.Node))
		go func() {
			hs := &http.Server{Addr: haCfg.Listen, Handler: ha.handler(), ReadHeaderTimeout: 5 * time.Second}
			log.Fatal(hs.ListenAndServe())
		}()
		ha.promote = func() {
			app := buildApp()
			cur.Store(app)
			haApp = app
			app.store.setOnSave(func() { ha.pushNow(false) })
			ha.ctl.Store(app.controlMux())
			handler.set(securityHeaders(app.routes()))
			go ha.replicate(app)
		}
		ha.onLead = func() { haOnLead(cur.Load(), haCfg) }
		log.Printf("ha: node %s starts as standby (%d members, quorum %d, panels %v)", haCfg.Node, len(haCfg.Order), haCfg.quorum(), haCfg.Panels)
		go ha.run()
	}

	srv := &http.Server{
		Addr:              *listen,
		Handler:           &handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		log.Printf("shutting down")
		if app := cur.Load(); app != nil {
			_ = app.rt.save(*dataDir)
		}
		if ha != nil && ha.isLeader() { // planned stop: hand over quickly
			ha.pushNow(true)
			ha.releaseAll()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	log.Printf("listening on %s (public %s)", *listen, *publicURL)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func newApp(dataDir, distDir string, st *Store) *App {
	app := &App{dataDir: dataDir, distDir: distDir, store: st, rt: newRuntime(), histCache: map[string]*cache{}}
	if err := app.rt.load(dataDir); err != nil {
		log.Printf("history not loaded: %v", err)
	}
	app.alerts = newAlerts(app)
	app.auth = newAuth(app)
	app.hub = newHub(app)
	return app
}

func (app *App) routes() http.Handler {
	mux := http.NewServeMux()
	authL := newLimiter(20, 10)   // login / setup / oauth callback
	enrollL := newLimiter(10, 5)  // agent enrollment
	agentL := newLimiter(30, 20)  // agent websocket (re)connects
	apiL := newLimiter(600, 120)  // general API
	adminL := newLimiter(300, 60) // admin writes

	a, h := app.auth, app.hub
	// public
	mux.HandleFunc("GET /api/me", limit(apiL, a.handleMe))
	mux.HandleFunc("GET /api/overview", limit(apiL, app.handleOverview))
	mux.HandleFunc("GET /api/servers/{id}/history", limit(apiL, app.handleHistory))
	mux.HandleFunc("GET /api/sites/{id}/history", limit(apiL, app.handleSiteHistory))
	// auth
	mux.HandleFunc("POST /api/setup", limit(authL, a.handleSetup))
	mux.HandleFunc("GET /auth/github/login", limit(authL, a.handleLogin))
	mux.HandleFunc("GET /auth/github/callback", limit(authL, a.handleCallback))
	mux.HandleFunc("POST /api/logout", limit(apiL, a.requireAdmin(a.handleLogout)))
	// agents
	mux.HandleFunc("POST /api/agent/enroll", limit(enrollL, h.handleEnroll))
	mux.HandleFunc("GET /api/agent/ws", limit(agentL, h.handleAgentWS))
	mux.HandleFunc("GET /api/agent/term", limit(agentL, h.handleTermAgent))
	mux.HandleFunc("GET /install.sh", limit(apiL, app.handleInstallScript))
	mux.HandleFunc("GET /dl/{file}", limit(apiL, app.handleDownload))
	// admin
	adm := func(f http.HandlerFunc) http.HandlerFunc { return limit(adminL, a.requireAdmin(f)) }
	mux.HandleFunc("GET /api/admin/data", adm(app.handleAdminData))
	mux.HandleFunc("POST /api/admin/servers", adm(app.handleServerCreate))
	mux.HandleFunc("PUT /api/admin/servers/{id}", adm(app.handleServerUpdate))
	mux.HandleFunc("DELETE /api/admin/servers/{id}", adm(app.handleServerDelete))
	mux.HandleFunc("POST /api/admin/servers/{id}/install", adm(app.handleServerInstall))
	mux.HandleFunc("POST /api/admin/servers/{id}/terminal", adm(h.handleTermCreate))
	mux.HandleFunc("GET /api/admin/term", adm(h.handleTermBrowser))
	mux.HandleFunc("POST /api/admin/sites", adm(app.handleSiteSave))
	mux.HandleFunc("PUT /api/admin/sites/{id}", adm(app.handleSiteSave))
	mux.HandleFunc("DELETE /api/admin/sites/{id}", adm(app.handleSiteDelete))
	mux.HandleFunc("PUT /api/admin/ping-targets", adm(app.handlePingTargets))
	mux.HandleFunc("PUT /api/admin/settings", adm(app.handleSettings))
	mux.HandleFunc("PUT /api/admin/alerts", adm(app.handleAlerts))
	mux.HandleFunc("POST /api/admin/alerts/test", adm(app.handleAlertTest))
	mux.HandleFunc("GET /api/admin/audit", adm(app.handleAudit))

	// static frontend
	_ = mime.AddExtensionType(".woff2", "font/woff2")
	static, _ := fs.Sub(web.FS, ".")
	fileServer := http.FileServer(http.FS(static))
	mux.HandleFunc("GET /static/", limit(apiL, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.StripPrefix("/static/", fileServer).ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /{$}", limit(apiL, func(w http.ResponseWriter, r *http.Request) {
		b, _ := web.FS.ReadFile("index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(b)
	}))
	return mux
}

// ---------------- agent distribution ----------------

var agentFiles = map[string]bool{"argus-agent-linux-amd64": true, "argus-agent-linux-arm64": true}

func (app *App) fileSHA(name string) (string, error) {
	f, err := os.Open(filepath.Join(app.distDir, name))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (app *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !agentFiles[name] {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, filepath.Join(app.distDir, name))
}

var installTpl = template.Must(template.New("install").Parse(installScript))

func (app *App) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	amd, err1 := app.fileSHA("argus-agent-linux-amd64")
	arm, err2 := app.fileSHA("argus-agent-linux-arm64")
	if err1 != nil || err2 != nil {
		http.Error(w, "agent binaries missing on server", 500)
		return
	}
	var pub string
	app.store.View(func(d *Data) { pub = d.Settings.PublicURL })
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = installTpl.Execute(w, map[string]string{"Server": pub, "SHAamd64": amd, "SHAarm64": arm})
}

const installScript = `#!/usr/bin/env bash
# Argus agent installer. Usage:
#   curl -fsSL {{.Server}}/install.sh | sudo bash -s -- --token TOKEN [--terminal] [--remove-nezha]
#   curl -fsSL {{.Server}}/install.sh | sudo bash -s -- --uninstall
# Unraid has no sudo and no systemd: run the same command as root without "sudo".
# There the agent lives on the flash drive (/boot/config/argus) and is started
# from /boot/config/go, because everything else is wiped on reboot.
set -euo pipefail
SERVER="{{.Server}}"
SHA_amd64="{{.SHAamd64}}"
SHA_arm64="{{.SHAarm64}}"
TOKEN=""; TERMINAL=0; UNINSTALL=0; REMOVE_NEZHA=0
while [ $# -gt 0 ]; do
  case "$1" in
    --token) TOKEN="${2:-}"; shift 2 ;;
    --terminal) TERMINAL=1; shift ;;
    --uninstall) UNINSTALL=1; shift ;;
    --remove-nezha) REMOVE_NEZHA=1; shift ;;
    *) echo "unknown argument: $1" >&2; exit 1 ;;
  esac
done
[ "$(id -u)" -eq 0 ] || { echo "please run as root (sudo)" >&2; exit 1; }
UNRAID=0; [ -f /etc/unraid-version ] && [ -d /boot/config ] && UNRAID=1
[ "$UNRAID" -eq 1 ] || command -v systemctl >/dev/null || { echo "systemd is required" >&2; exit 1; }
UDIR=/boot/config/argus; UGO=/boot/config/go; UPID=/var/run/argus-agent.pid
unraid_stop() {
  if [ -f "$UPID" ]; then kill "$(cat "$UPID")" 2>/dev/null || true; rm -f "$UPID"; fi
  pkill -x argus-agent 2>/dev/null || true
}
unraid_unhook() {
  [ -f "$UGO" ] && sed -i '/# argus-agent$/d' "$UGO" || true
}

if [ "$UNRAID" -eq 1 ] && [ "$UNINSTALL" -eq 1 ]; then
  unraid_stop; unraid_unhook
  rm -rf "$UDIR" /usr/local/bin/argus-agent /var/log/argus-agent.log
  echo "argus-agent removed (Unraid)"; exit 0
fi

if [ "$UNINSTALL" -eq 1 ]; then
  systemctl disable --now argus-agent 2>/dev/null || true
  rm -f /etc/systemd/system/argus-agent.service /usr/local/bin/argus-agent
  rm -rf /etc/argus
  id argus-agent >/dev/null 2>&1 && userdel argus-agent || true
  systemctl daemon-reload
  echo "argus-agent removed"; exit 0
fi
[ -n "$TOKEN" ] || { echo "--token is required" >&2; exit 1; }

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64; SHA="$SHA_amd64" ;;
  aarch64|arm64) ARCH=arm64; SHA="$SHA_arm64" ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac

TMP="$(mktemp)"; trap 'rm -f "$TMP"' EXIT
curl -fsSL --proto '=https' --tlsv1.2 "$SERVER/dl/argus-agent-linux-$ARCH" -o "$TMP"
echo "$SHA  $TMP" | sha256sum -c --quiet - || { echo "checksum mismatch, aborting" >&2; exit 1; }

if [ "$UNRAID" -eq 1 ]; then
  # Unraid: binary and config on the flash drive, copied to RAM and started at boot.
  unraid_stop
  mkdir -p "$UDIR"
  cp "$TMP" "$UDIR/argus-agent"
  install -m 0755 -o root -g root "$TMP" /usr/local/bin/argus-agent
  if [ "$TERMINAL" -eq 1 ]; then
    /usr/local/bin/argus-agent enroll --server "$SERVER" --token "$TOKEN" --terminal --config "$UDIR/agent.json"
  else
    /usr/local/bin/argus-agent enroll --server "$SERVER" --token "$TOKEN" --config "$UDIR/agent.json"
  fi
  cat > "$UDIR/start.sh" <<'START'
#!/bin/bash
# Started from /boot/config/go at boot. Restarts the agent if it exits.
D=/boot/config/argus; PID=/var/run/argus-agent.pid
if [ -f "$PID" ] && kill -0 "$(cat "$PID")" 2>/dev/null; then exit 0; fi
install -m 0755 -o root -g root "$D/argus-agent" /usr/local/bin/argus-agent || exit 1
setsid nohup bash -c 'echo $$ > /var/run/argus-agent.pid
while :; do
  /usr/local/bin/argus-agent run --config /boot/config/argus/agent.json >>/var/log/argus-agent.log 2>&1
  [ "$(wc -c < /var/log/argus-agent.log)" -gt 1048576 ] && : > /var/log/argus-agent.log
  sleep 5
done' >/dev/null 2>&1 < /dev/null &
START
  unraid_unhook
  [ -f "$UGO" ] || printf '#!/bin/bash\n' > "$UGO"
  echo 'bash /boot/config/argus/start.sh # argus-agent' >> "$UGO"
  bash "$UDIR/start.sh"
  sleep 3
  if pgrep -x argus-agent >/dev/null; then
    echo "argus-agent is running on Unraid (user: root; starts at boot from $UGO)"
  else
    tail -n 20 /var/log/argus-agent.log 2>/dev/null; exit 1
  fi
  [ "$REMOVE_NEZHA" -eq 1 ] && echo "note: --remove-nezha is not supported on Unraid, skipped"
  exit 0
fi

systemctl stop argus-agent 2>/dev/null || true
install -m 0755 -o root -g root "$TMP" /usr/local/bin/argus-agent

if [ "$TERMINAL" -eq 1 ]; then
  RUNUSER=root
  /usr/local/bin/argus-agent enroll --server "$SERVER" --token "$TOKEN" --terminal
  chown root:root /etc/argus/agent.json; chmod 600 /etc/argus/agent.json
  HARDEN=""
else
  RUNUSER=argus-agent
  id argus-agent >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin argus-agent
  /usr/local/bin/argus-agent enroll --server "$SERVER" --token "$TOKEN"
  chown root:argus-agent /etc/argus/agent.json; chmod 640 /etc/argus/agent.json
  HARDEN="NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictSUIDSGID=yes
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
CapabilityBoundingSet=
AmbientCapabilities=
SystemCallArchitectures=native
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
MemoryMax=96M
CPUQuota=25%"
fi

cat > /etc/systemd/system/argus-agent.service <<UNIT
[Unit]
Description=Argus monitoring agent
After=network-online.target
Wants=network-online.target

[Service]
User=$RUNUSER
ExecStart=/usr/local/bin/argus-agent run
Restart=always
RestartSec=5
$HARDEN

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now argus-agent
sleep 2
systemctl is-active --quiet argus-agent && echo "argus-agent is running (user: $RUNUSER)" || { journalctl -u argus-agent -n 20 --no-pager; exit 1; }

if [ "$REMOVE_NEZHA" -eq 1 ]; then
  for s in nezha-agent nezha-agent.service; do systemctl disable --now "$s" 2>/dev/null || true; done
  rm -f /etc/systemd/system/nezha-agent.service; rm -rf /opt/nezha/agent
  systemctl daemon-reload
  echo "old nezha agent removed"
fi
`

// ---------------- CLI ----------------

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func subcommand(cmd string, args []string) {
	if cmd == "version" {
		fmt.Println("argus-server", version)
		return
	}
	fsf := flag.NewFlagSet(cmd, flag.ExitOnError)
	dataDir := fsf.String("data", env("ARGUS_DATA", "/var/lib/argus"), "data directory")
	timeout := fsf.Duration("timeout", 10*time.Minute, "exec: per-server timeout")
	_ = fsf.Parse(args)
	switch cmd {
	case "witness":
		runWitness()
		return
	case "ha":
		cliHAStatus()
		return
	case "servers":
		cliServers(*dataDir)
		return
	case "exec":
		if fsf.NArg() < 2 {
			fatalf("usage: argus-server exec [--timeout 10m] <server|a,b|all> 'command'")
		}
		cliExec(*dataDir, fsf.Arg(0), strings.Join(fsf.Args()[1:], " "), *timeout)
		return
	case "shell":
		if fsf.NArg() != 1 {
			fatalf("usage: argus-server shell <server>")
		}
		cliShell(*dataDir, fsf.Arg(0))
		return
	}
	if cmd == "setup-code" {
		b, err := os.ReadFile(filepath.Join(*dataDir, "setup-code"))
		if err != nil {
			log.Fatal("no setup code: an admin is already bound (use reset-admin), or the server has not started yet")
		}
		fmt.Print(string(b))
		return
	}
	st, err := openStore(*dataDir)
	if err != nil {
		log.Fatal(err)
	}
	switch cmd {
	case "reset-admin":
		// local recovery: unbind the admin; a new setup code is generated on next start
		_ = st.Update(func(d *Data) error {
			d.Settings.AdminGitHubID, d.Settings.AdminLogin = 0, ""
			return nil
		})
		fmt.Println("admin unbound; restart argus-server and read the new setup code from", filepath.Join(*dataDir, "setup-code"))
	case "seed":
		// seed servers from a JSON array of ServerCfg (bulk import, e.g. when migrating from another panel)
		if fsf.NArg() != 1 {
			log.Fatal("usage: argus-server seed [--data DIR] servers.json")
		}
		b, err := os.ReadFile(fsf.Arg(0))
		if err != nil {
			log.Fatal(err)
		}
		var list []ServerCfg
		if err := json.Unmarshal(b, &list); err != nil {
			log.Fatal(err)
		}
		_ = st.Update(func(d *Data) error {
			for i := range list {
				s := list[i]
				s.ID, s.CreatedAt, s.SecretHash = randHex(6), time.Now(), ""
				d.Servers = append(d.Servers, &s)
			}
			return nil
		})
		fmt.Printf("seeded %d servers\n", len(list))
	case "install-token":
		// local helper (stop the service first): print an install command for a server by name or id
		if fsf.NArg() != 1 {
			log.Fatal("usage: argus-server install-token [--data DIR] <server name or id>")
		}
		tok := randHex(24)
		var pub, id string
		err := st.Update(func(d *Data) error {
			for _, s := range d.Servers {
				if s.ID == fsf.Arg(0) || s.Name == fsf.Arg(0) {
					id = s.ID
				}
			}
			if id == "" {
				return fmt.Errorf("server %q not found", fsf.Arg(0))
			}
			d.Enrollments = append(d.Enrollments, Enrollment{TokenHash: sha256Hex(tok), ServerID: id, Expires: time.Now().Add(24 * time.Hour)})
			pub = d.Settings.PublicURL
			return nil
		})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("curl -fsSL %s/install.sh | sudo bash -s -- --token %s\n", pub, tok)
	default:
		log.Fatalf("unknown command %q (commands: witness, ha, servers, exec, shell, setup-code, reset-admin, seed, install-token, version)", cmd)
	}
}
