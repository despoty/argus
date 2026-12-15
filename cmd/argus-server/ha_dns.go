package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

// swapHandler lets the public listener switch from the standby page to the
// dashboard without restarting the HTTP server.
type swapHandler struct{ h atomic.Value }

func (s *swapHandler) set(h http.Handler) { s.h.Store(&h) }

func (s *swapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*s.h.Load().(*http.Handler)).ServeHTTP(w, r)
}

type dnsConfig struct {
	Token, Zone, Name, IPv4, IPv6 string
}

func (d dnsConfig) enabled() bool {
	return d.Token != "" && d.Zone != "" && d.Name != "" && (d.IPv4 != "" || d.IPv6 != "")
}

// haOnLead runs after promotion: point DNS here and tell the admin.
func haOnLead(app *App, cfg *haConfig) {
	msg := fmt.Sprintf("🔁 面板主节点已切换到 <b>%s</b>", esc(cfg.Node))
	if cfg.DNS.enabled() {
		var err error
		for i := 0; i < 5; i++ {
			if err = cfDNSPoint(cfg.DNS); err == nil {
				break
			}
			time.Sleep(time.Duration(i+1) * 5 * time.Second)
		}
		if err != nil {
			log.Printf("ha: DNS update failed: %v", err)
			msg += "\n⚠️ DNS 更新失败：" + esc(err.Error())
		} else {
			log.Printf("ha: DNS %s now points to %s", cfg.DNS.Name, cfg.Node)
			msg += "，DNS 已指向本节点"
		}
	}
	if app != nil {
		app.alerts.notify("", msg, 0)
	}
}

type cfRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

func cfDo(ctx context.Context, token, method, path string, body any, out any) error {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.cloudflare.com/client/v4"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env struct {
		Success bool            `json:"success"`
		Errors  []any           `json:"errors"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("cloudflare %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if !env.Success {
		return fmt.Errorf("cloudflare %s %s: %v", method, path, env.Errors)
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

// cfDNSPoint makes the A/AAAA records of cfg.Name point at this node (TTL 60,
// proxied flag preserved), creating or deleting records as needed.
func cfDNSPoint(cfg dnsConfig) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var zones []struct {
		ID string `json:"id"`
	}
	if err := cfDo(ctx, cfg.Token, "GET", "/zones?name="+url.QueryEscape(cfg.Zone), nil, &zones); err != nil {
		return err
	}
	if len(zones) != 1 {
		return fmt.Errorf("zone %s not found", cfg.Zone)
	}
	zid := zones[0].ID
	for typ, want := range map[string]string{"A": cfg.IPv4, "AAAA": cfg.IPv6} {
		var recs []cfRecord
		if err := cfDo(ctx, cfg.Token, "GET", "/zones/"+zid+"/dns_records?type="+typ+"&name="+url.QueryEscape(cfg.Name), nil, &recs); err != nil {
			return err
		}
		proxied := len(recs) > 0 && recs[0].Proxied
		switch {
		case want == "": // this node has no address of this family: remove stale records
			for _, r := range recs {
				if err := cfDo(ctx, cfg.Token, "DELETE", "/zones/"+zid+"/dns_records/"+r.ID, nil, nil); err != nil {
					return err
				}
			}
		case len(recs) == 0:
			if err := cfDo(ctx, cfg.Token, "POST", "/zones/"+zid+"/dns_records", cfRecord{Type: typ, Name: cfg.Name, Content: want, TTL: 60}, nil); err != nil {
				return err
			}
		default:
			for i, r := range recs {
				if i > 0 { // keep exactly one record per family
					if err := cfDo(ctx, cfg.Token, "DELETE", "/zones/"+zid+"/dns_records/"+r.ID, nil, nil); err != nil {
						return err
					}
					continue
				}
				if r.Content == want && (r.TTL == 60 || proxied) {
					continue
				}
				ttl := 60
				if proxied {
					ttl = 1 // automatic
				}
				if err := cfDo(ctx, cfg.Token, "PATCH", "/zones/"+zid+"/dns_records/"+r.ID, map[string]any{"content": want, "ttl": ttl}, nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
