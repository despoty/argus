package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"argus/internal/proto"
)

// ---------------- TCP ping ----------------

const probesPerRound = 5

func (a *agent) pingLoop(ctx context.Context, targets []proto.PingTarget, interval int) {
	if len(targets) == 0 {
		return
	}
	if interval < 30 {
		interval = 60
	}
	round := func() {
		res := make([]proto.PingResult, len(targets))
		done := make(chan struct{}, len(targets))
		for i, t := range targets {
			go func(i int, t proto.PingTarget) {
				res[i] = tcpPing(ctx, t)
				done <- struct{}{}
			}(i, t)
		}
		for range targets {
			<-done
		}
		if ctx.Err() == nil {
			a.push(proto.Msg{T: "ping", Ping: res})
		}
	}
	round()
	tk := time.NewTicker(time.Duration(interval) * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			round()
		}
	}
}

func tcpPing(ctx context.Context, t proto.PingTarget) proto.PingResult {
	r := proto.PingResult{ID: t.ID, Loss: 1}
	if t.Port <= 0 || t.Port > 65535 || t.Host == "" {
		return r
	}
	var sum float64
	ok := 0
	d := net.Dialer{Timeout: 3 * time.Second}
	for i := 0; i < probesPerRound; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return r
			case <-time.After(time.Second):
			}
		}
		// resolve first so DNS time is not counted as latency
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, t.Host)
		if err != nil || len(ips) == 0 {
			continue
		}
		target := net.JoinHostPort(ips[0].IP.String(), strconv.Itoa(t.Port))
		start := time.Now()
		c, err := d.DialContext(ctx, "tcp", target)
		if err != nil {
			continue
		}
		sum += float64(time.Since(start).Microseconds()) / 1000
		c.Close()
		ok++
	}
	if ok > 0 {
		r.Ms = sum / float64(ok)
	}
	r.Loss = float64(probesPerRound-ok) / probesPerRound
	return r
}

// ---------------- HTTP checks ----------------

var errTooManyRedirects = errors.New("too many redirects")

func (a *agent) httpLoop(ctx context.Context, c proto.HTTPCheck) {
	iv := c.IntervalS
	if iv < 30 {
		iv = 60
	}
	// spread checks so they don't all fire together
	select {
	case <-ctx.Done():
		return
	case <-time.After(jitter(time.Duration(iv) * time.Second / 4)):
	}
	tk := time.NewTicker(time.Duration(iv) * time.Second)
	defer tk.Stop()
	for {
		r := httpCheck(ctx, c)
		if ctx.Err() != nil {
			return
		}
		a.push(proto.Msg{T: "http", HTTP: []proto.HTTPResult{r}})
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

func httpCheck(ctx context.Context, c proto.HTTPCheck) proto.HTTPResult {
	r := proto.HTTPResult{ID: c.ID, CertDays: -1, At: time.Now().Unix()}
	to := c.TimeoutS
	if to <= 0 || to > 60 {
		to = 10
	}
	method := strings.ToUpper(c.Method)
	if method != "HEAD" {
		method = "GET"
	}
	tr := &http.Transport{
		Proxy:               nil, // never use env proxies
		TLSHandshakeTimeout: time.Duration(to) * time.Second,
		DisableKeepAlives:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	}
	defer tr.CloseIdleConnections()
	cl := &http.Client{
		Transport: tr,
		Timeout:   time.Duration(to) * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errTooManyRedirects
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL, nil)
	if err != nil {
		r.Err = "bad url"
		return r
	}
	req.Header.Set("User-Agent", "Argus-Monitor/"+proto.Version)
	start := time.Now()
	resp, err := cl.Do(req)
	if err != nil {
		r.Err = shortErr(err)
		r.Ms = float64(time.Since(start).Milliseconds())
		return r
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	r.Ms = float64(time.Since(start).Milliseconds())
	r.Code = resp.StatusCode
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		r.CertDays = int(time.Until(resp.TLS.PeerCertificates[0].NotAfter).Hours() / 24)
	}
	min, max := c.ExpectMin, c.ExpectMax
	if min == 0 && max == 0 {
		min, max = 200, 399
	}
	r.OK = r.Code >= min && r.Code <= max
	if !r.OK {
		r.Err = fmt.Sprintf("status %d", r.Code)
	} else if c.Keyword != "" && !strings.Contains(string(body), c.Keyword) {
		r.OK = false
		r.Err = "keyword not found"
	}
	return r
}

func shortErr(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case strings.Contains(err.Error(), "certificate"):
		return "tls certificate error"
	case strings.Contains(err.Error(), "no such host"):
		return "dns resolution failed"
	case strings.Contains(err.Error(), "connection refused"):
		return "connection refused"
	case errors.Is(err, errTooManyRedirects):
		return "too many redirects"
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}
