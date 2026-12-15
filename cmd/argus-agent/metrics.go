package main

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"argus/internal/proto"
)

// All metrics come straight from /proc and statfs: no external commands except an
// optional, fixed-argument systemd-detect-virt call.

func readFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func collectHost() proto.HostInfo {
	h := proto.HostInfo{Arch: runtime.GOARCH, CPUCores: runtime.NumCPU()}
	h.Hostname, _ = os.Hostname()
	for _, line := range strings.Split(readFile("/etc/os-release"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "ID":
			h.OS = v
		case "VERSION_ID":
			h.OSVersion = v
		}
	}
	if h.OSVersion == "" {
		h.OSVersion = strings.TrimSpace(readFile("/etc/debian_version"))
	}
	detectAppliance(&h)
	var u syscall.Utsname
	if syscall.Uname(&u) == nil {
		h.Kernel = utsString(u.Release[:])
		h.Arch = utsString(u.Machine[:])
	}
	for _, line := range strings.Split(readFile("/proc/cpuinfo"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "model name" || k == "Model" || k == "cpu model" {
			h.CPUModel = strings.TrimSpace(v)
			break
		}
	}
	if h.CPUModel == "" && runtime.GOARCH == "arm64" {
		h.CPUModel = "ARM64 (" + strings.TrimSpace(readFile("/sys/devices/virtual/dmi/id/product_name")) + ")"
	}
	h.Virtualization = detectVirt()
	mi := meminfo()
	h.MemTotal = mi["MemTotal"]
	h.SwapTotal = mi["SwapTotal"]
	total, _, mounts := diskUsage()
	h.DiskTotal = total
	h.Mounts = mounts
	if up := uptimeSeconds(); up > 0 {
		h.BootTime = time.Now().Unix() - up
	}
	return h
}

func utsString(b []int8) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c == 0 {
			break
		}
		out = append(out, byte(c))
	}
	return string(out)
}

func detectVirt() string {
	if p, err := exec.LookPath("systemd-detect-virt"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, p).Output()
		if v := strings.TrimSpace(string(out)); v != "" && v != "none" {
			return v
		}
		return ""
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "docker"
	}
	if _, err := os.Stat("/proc/user_beancounters"); err == nil {
		return "openvz"
	}
	return ""
}

func meminfo() map[string]uint64 {
	m := map[string]uint64{}
	for _, line := range strings.Split(readFile("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 {
			v, _ := strconv.ParseUint(f[1], 10, 64)
			m[strings.TrimSuffix(f[0], ":")] = v * 1024
		}
	}
	return m
}

var realFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "jfs": true, "reiserfs": true, "bcachefs": true, "vfat": false,
	"exfat": true, "ntfs": true, "ntfs3": true, "fuseblk": true,
}

// diskUsage sums real filesystems, counting each device (or zfs pool) once.
func diskUsage() (total, used uint64, mounts []string) {
	seen := map[string]bool{}
	for _, line := range strings.Split(readFile("/proc/mounts"), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || !realFS[f[2]] {
			continue
		}
		dev, mp := f[0], f[1]
		if strings.HasPrefix(mp, "/var/lib/docker") || strings.HasPrefix(mp, "/snap") || strings.HasPrefix(mp, "/run") {
			continue
		}
		key := dev
		if f[2] == "zfs" {
			key, _, _ = strings.Cut(dev, "/")
		}
		if seen[key] {
			continue
		}
		var st syscall.Statfs_t
		if syscall.Statfs(mp, &st) != nil || st.Blocks == 0 {
			continue
		}
		seen[key] = true
		bs := uint64(st.Bsize)
		total += st.Blocks * bs
		used += (st.Blocks - st.Bfree) * bs
		mounts = append(mounts, mp)
	}
	return
}

func uptimeSeconds() int64 {
	f := strings.Fields(readFile("/proc/uptime"))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

type collector struct {
	lastIdle, lastTotal uint64
	lastRx, lastTx      uint64
	lastNet             time.Time
	lastDisk            time.Time
	diskTotal, diskUsed uint64
}

func newCollector() *collector {
	c := &collector{}
	c.lastIdle, c.lastTotal = cpuTimes()
	c.lastRx, c.lastTx = netTotals()
	c.lastNet = time.Now()
	return c
}

func cpuTimes() (idle, total uint64) {
	sc := bufio.NewScanner(bytes.NewReader([]byte(readFile("/proc/stat"))))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) > 4 && f[0] == "cpu" {
			for i, s := range f[1:] {
				v, _ := strconv.ParseUint(s, 10, 64)
				if i >= 8 { // guest/guest_nice are already included in user/nice
					break
				}
				total += v
				if i == 3 || i == 4 { // idle + iowait
					idle += v
				}
			}
			return
		}
	}
	return
}

var skipIface = []string{"lo", "veth", "docker", "br-", "virbr", "cni", "flannel", "kube", "lxc", "vnet", "tap", "dummy", "ifb"}

func netTotals() (rx, tx uint64) {
	lines := strings.Split(readFile("/proc/net/dev"), "\n")
	for _, line := range lines {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		skip := false
		for _, p := range skipIface {
			if strings.HasPrefix(name, p) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		f := strings.Fields(rest)
		if len(f) >= 9 {
			r, _ := strconv.ParseUint(f[0], 10, 64)
			t, _ := strconv.ParseUint(f[8], 10, 64)
			rx += r
			tx += t
		}
	}
	return
}

func countLines(paths ...string) int {
	n := 0
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		first := true
		for sc.Scan() {
			if first {
				first = false
				continue
			}
			n++
		}
		f.Close()
	}
	return n
}

func countProcs() int {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if c := e.Name()[0]; c >= '0' && c <= '9' {
			n++
		}
	}
	return n
}

func (c *collector) collect() proto.State {
	var s proto.State
	idle, total := cpuTimes()
	if dt := total - c.lastTotal; dt > 0 && total >= c.lastTotal {
		s.CPU = 100 * float64(dt-(idle-c.lastIdle)) / float64(dt)
	}
	c.lastIdle, c.lastTotal = idle, total

	if f := strings.Fields(readFile("/proc/loadavg")); len(f) >= 3 {
		s.Load1, _ = strconv.ParseFloat(f[0], 64)
		s.Load5, _ = strconv.ParseFloat(f[1], 64)
		s.Load15, _ = strconv.ParseFloat(f[2], 64)
	}
	mi := meminfo()
	if avail, ok := mi["MemAvailable"]; ok {
		s.MemUsed = mi["MemTotal"] - avail
	} else {
		s.MemUsed = mi["MemTotal"] - mi["MemFree"] - mi["Buffers"] - mi["Cached"]
	}
	s.SwapUsed = mi["SwapTotal"] - mi["SwapFree"]

	if time.Since(c.lastDisk) > 30*time.Second { // statfs is cheap, but no need every tick
		c.diskTotal, c.diskUsed, _ = diskUsage()
		c.lastDisk = time.Now()
	}
	s.DiskTotal, s.DiskUsed = c.diskTotal, c.diskUsed

	rx, tx := netTotals()
	now := time.Now()
	if el := now.Sub(c.lastNet).Seconds(); el > 0 && rx >= c.lastRx && tx >= c.lastTx {
		s.NetRx = uint64(float64(rx-c.lastRx) / el)
		s.NetTx = uint64(float64(tx-c.lastTx) / el)
	}
	c.lastRx, c.lastTx, c.lastNet = rx, tx, now
	s.NetRxSum, s.NetTxSum = rx, tx

	s.TCP = countLines("/proc/net/tcp", "/proc/net/tcp6")
	s.UDP = countLines("/proc/net/udp", "/proc/net/udp6")
	s.Procs = countProcs()
	s.Uptime = uptimeSeconds()
	return s
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// kv reads `key = value` / `key="value"` pairs from small config files.
func kv(path, key string) string {
	for _, line := range strings.Split(readFile(path), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return ""
}

// detectAppliance recognises NAS / hypervisor systems whose os-release is
// missing or just says "debian".
func detectAppliance(h *proto.HostInfo) {
	switch {
	case exists("/etc.defaults/VERSION") || exists("/etc/synoinfo.conf"):
		h.OS, h.OSVersion = "dsm", kv("/etc.defaults/VERSION", "productversion")
	case exists("/etc/config/uLinux.conf"):
		h.OS, h.OSVersion = "qts", kv("/etc/config/uLinux.conf", "Version")
		if strings.Contains(strings.ToLower(readFile("/etc/platform.conf")), "quts") {
			h.OS = "quts"
		}
	case exists("/etc/unraid-version"):
		h.OS, h.OSVersion = "unraid", kv("/etc/unraid-version", "version")
	case exists("/usr/share/truenas") || exists("/etc/truenas_conf") || strings.Contains(strings.ToLower(readFile("/etc/version")), "truenas"):
		h.OS, h.OSVersion = "truenas", strings.TrimSpace(readFile("/etc/version"))
	case exists("/etc/openmediavault"):
		h.OS = "openmediavault"
	case exists("/usr/bin/pveversion") || exists("/etc/pve"):
		h.OS = "proxmox"
	}
	if len(h.OSVersion) > 32 {
		h.OSVersion = h.OSVersion[:32]
	}
}
