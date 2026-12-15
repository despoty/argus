package main

// Monthly traffic accounting. Agents report interface counters since boot; the
// server adds up their increases per billing period, so reboots and server
// restarts do not lose or double-count traffic.
//
// The period resets on a day of the month: by default the day of the billing
// date (the same day the server renews), or the 1st for free / unbilled servers.
// Both the day and what counts (in+out, out, in, max) can be set per server.

import (
	"time"

	"argus/internal/proto"
)

// Traffic is persisted with the history snapshot.
type Traffic struct {
	Period string    `json:"period"` // start of the current period, YYYY-MM-DD
	Rx     uint64    `json:"rx"`     // bytes in this period
	Tx     uint64    `json:"tx"`
	Since  time.Time `json:"since"` // counting started (after the period start if Argus came later)
	LastRx uint64    `json:"last_rx"`
	LastTx uint64    `json:"last_tx"`
	Boot   int64     `json:"boot"` // agent boot time of the last sample, to detect reboots
}

type trafficPeriod struct {
	Start, Next time.Time
	Day         int
}

func daysIn(y int, m time.Month, loc *time.Location) int {
	return time.Date(y, m+1, 0, 0, 0, 0, 0, loc).Day()
}

// resetDay: the configured day, else the billing day, else the 1st.
func resetDay(s *ServerCfg, now time.Time) int {
	if s.TrafficResetDay >= 1 && s.TrafficResetDay <= 31 {
		return s.TrafficResetDay
	}
	switch s.Billing.Cycle {
	case "", "free", "once":
		return 1
	}
	if end, ok := nextBillingEnd(s.Billing, now); ok {
		return end.Day()
	}
	for _, d := range []string{s.Billing.End, s.Billing.Start} {
		if t, err := time.Parse("2006-01-02", d); err == nil {
			return t.Day()
		}
	}
	return 1
}

func periodFor(day int, now time.Time) trafficPeriod {
	loc := now.Location()
	at := func(y int, m time.Month) time.Time {
		if m < 1 {
			y, m = y-1, m+12
		} else if m > 12 {
			y, m = y+1, m-12
		}
		return time.Date(y, m, min(day, daysIn(y, m, loc)), 0, 0, 0, 0, loc)
	}
	y, m := now.Year(), now.Month()
	start := at(y, m)
	if start.After(now) {
		start = at(y, m-1)
		return trafficPeriod{Start: start, Next: at(y, m), Day: day}
	}
	return trafficPeriod{Start: start, Next: at(y, m+1), Day: day}
}

// addTraffic folds one state sample into the period counters (rt.mu held).
func (l *Live) addTraffic(st proto.State, p trafficPeriod, now time.Time) {
	t := &l.Traffic
	key := p.Start.Format("2006-01-02")
	boot := l.Host.BootTime
	if t.Period == "" {
		// first sample ever: if the machine booted inside this period, its
		// since-boot counters are exactly this period's traffic
		t.Period, t.Since = key, now
		if boot > 0 && boot >= p.Start.Unix() {
			t.Rx, t.Tx, t.Since = st.NetRxSum, st.NetTxSum, p.Start
		}
	} else {
		var dRx, dTx uint64
		if st.NetRxSum >= t.LastRx && st.NetTxSum >= t.LastTx && (boot == 0 || t.Boot == 0 || boot == t.Boot) {
			dRx, dTx = st.NetRxSum-t.LastRx, st.NetTxSum-t.LastTx
		} else { // counters reset: reboot or interface change
			dRx, dTx = st.NetRxSum, st.NetTxSum
		}
		if t.Period != key { // new period
			t.Period, t.Rx, t.Tx, t.Since = key, 0, 0, p.Start
		}
		t.Rx += dRx
		t.Tx += dTx
	}
	t.LastRx, t.LastTx, t.Boot = st.NetRxSum, st.NetTxSum, boot
}

func trafficUsed(mode string, rx, tx uint64) uint64 {
	switch mode {
	case "out":
		return tx
	case "in":
		return rx
	case "max":
		return max(rx, tx)
	}
	return rx + tx
}

type pubTraffic struct {
	Rx    uint64  `json:"rx"`
	Tx    uint64  `json:"tx"`
	Used  uint64  `json:"used"`
	Limit float64 `json:"limit_gb,omitempty"`
	Mode  string  `json:"mode"`
	Start string  `json:"start"`
	Next  string  `json:"next"`
	Day   int     `json:"day"`
	Since int64   `json:"since,omitempty"` // set when counting began after the period start
}

func makePubTraffic(s *ServerCfg, t Traffic, now time.Time) *pubTraffic {
	p := periodFor(resetDay(s, now), now)
	mode := s.TrafficMode
	if mode == "" {
		mode = "sum"
	}
	out := &pubTraffic{Limit: s.TrafficLimitGB, Mode: mode, Day: p.Day,
		Start: p.Start.Format("2006-01-02"), Next: p.Next.Format("2006-01-02")}
	if t.Period == out.Start { // otherwise nothing counted yet in this period
		out.Rx, out.Tx = t.Rx, t.Tx
		if t.Since.After(p.Start) {
			out.Since = t.Since.Unix()
		}
	}
	out.Used = trafficUsed(mode, out.Rx, out.Tx)
	return out
}
