package main

import (
	"testing"
	"time"

	"argus/internal/proto"
)

func d(s string) time.Time { t, _ := time.ParseInLocation("2006-01-02 15:04", s, time.UTC); return t }

func TestPeriodFor(t *testing.T) {
	cases := []struct {
		day         int
		now         string
		start, next string
	}{
		{1, "2026-12-15 10:00", "2026-12-01", "2027-01-01"},
		{12, "2026-12-15 10:00", "2026-12-12", "2027-01-12"},
		{20, "2026-12-15 10:00", "2026-11-20", "2026-12-20"},
		{31, "2027-02-15 10:00", "2027-01-31", "2027-02-28"}, // short month clamps
		{31, "2027-03-01 00:00", "2027-02-28", "2027-03-31"},
		{15, "2026-12-15 00:00", "2026-12-15", "2027-01-15"}, // reset instant belongs to the new period
		{10, "2027-01-05 00:00", "2026-12-10", "2027-01-10"}, // across the year
	}
	for _, c := range cases {
		p := periodFor(c.day, d(c.now))
		if got := p.Start.Format("2006-01-02"); got != c.start {
			t.Errorf("day %d at %s: start %s, want %s", c.day, c.now, got, c.start)
		}
		if got := p.Next.Format("2006-01-02"); got != c.next {
			t.Errorf("day %d at %s: next %s, want %s", c.day, c.now, got, c.next)
		}
	}
}

func TestResetDay(t *testing.T) {
	now := d("2026-12-15 10:00")
	if got := resetDay(&ServerCfg{Billing: Billing{Cycle: "free"}}, now); got != 1 {
		t.Errorf("free: %d", got)
	}
	if got := resetDay(&ServerCfg{}, now); got != 1 {
		t.Errorf("no billing: %d", got)
	}
	if got := resetDay(&ServerCfg{Billing: Billing{Cycle: "year", Start: "2025-04-10", End: "2027-04-10"}}, now); got != 10 {
		t.Errorf("yearly on the 10th: %d", got)
	}
	if got := resetDay(&ServerCfg{TrafficResetDay: 5, Billing: Billing{Cycle: "year", End: "2027-04-10"}}, now); got != 5 {
		t.Errorf("custom: %d", got)
	}
}

func TestAddTraffic(t *testing.T) {
	const G = 1 << 30
	l := &Live{Host: proto.HostInfo{BootTime: d("2026-12-05 00:00").Unix()}}
	p := periodFor(1, d("2026-12-15 10:00"))
	// booted inside the period: since-boot counters are this period's traffic
	l.addTraffic(proto.State{NetRxSum: 10 * G, NetTxSum: 4 * G}, p, d("2026-12-15 10:00"))
	if l.Traffic.Rx != 10*G || l.Traffic.Tx != 4*G {
		t.Fatalf("seed: %+v", l.Traffic)
	}
	l.addTraffic(proto.State{NetRxSum: 11 * G, NetTxSum: 5 * G}, p, d("2026-12-15 11:00"))
	if l.Traffic.Rx != 11*G || l.Traffic.Tx != 5*G {
		t.Fatalf("delta: %+v", l.Traffic)
	}
	// reboot: counters restart from zero
	l.Host.BootTime = d("2026-12-16 00:00").Unix()
	l.addTraffic(proto.State{NetRxSum: 1 * G, NetTxSum: 1 * G}, p, d("2026-12-16 01:00"))
	if l.Traffic.Rx != 12*G || l.Traffic.Tx != 6*G {
		t.Fatalf("reboot: %+v", l.Traffic)
	}
	// new period starts from what was used after the reset
	p2 := periodFor(1, d("2027-01-01 00:05"))
	l.addTraffic(proto.State{NetRxSum: 2 * G, NetTxSum: 1 * G}, p2, d("2027-01-01 00:05"))
	if l.Traffic.Rx != 1*G || l.Traffic.Tx != 0 || l.Traffic.Period != "2027-01-01" {
		t.Fatalf("rollover: %+v", l.Traffic)
	}
	pt := makePubTraffic(&ServerCfg{TrafficMode: "max"}, Traffic{Period: "2027-01-01", Rx: 3, Tx: 7}, d("2027-01-02 00:00"))
	if pt.Used != 7 || pt.Next != "2027-02-01" {
		t.Fatalf("pub: %+v", pt)
	}
}
