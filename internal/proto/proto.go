// Package proto defines the JSON messages exchanged between argus-agent and argus-server.
// Every message is a single websocket text frame: {"t": "<type>", ...}.
package proto

const Version = "1.0.0"

// Limits shared by both sides (defence against oversized / malicious frames).
const (
	MaxControlFrame = 256 << 10 // 256 KiB per control message
	MaxTermFrame    = 64 << 10  // 64 KiB per terminal frame
	MaxPingTargets  = 16
	MaxHTTPChecks   = 64
)

type HostInfo struct {
	Hostname       string   `json:"hostname"`
	OS             string   `json:"os"`
	OSVersion      string   `json:"os_version"`
	Kernel         string   `json:"kernel"`
	Arch           string   `json:"arch"`
	CPUModel       string   `json:"cpu_model"`
	CPUCores       int      `json:"cpu_cores"`
	Virtualization string   `json:"virt"`
	MemTotal       uint64   `json:"mem_total"`
	SwapTotal      uint64   `json:"swap_total"`
	DiskTotal      uint64   `json:"disk_total"`
	BootTime       int64    `json:"boot_time"`
	IPv4           string   `json:"ipv4,omitempty"`
	IPv6           string   `json:"ipv6,omitempty"`
	Mounts         []string `json:"mounts,omitempty"`
}

type State struct {
	CPU       float64 `json:"cpu"`
	Load1     float64 `json:"load1"`
	Load5     float64 `json:"load5"`
	Load15    float64 `json:"load15"`
	MemUsed   uint64  `json:"mem_used"`
	SwapUsed  uint64  `json:"swap_used"`
	DiskUsed  uint64  `json:"disk_used"`
	DiskTotal uint64  `json:"disk_total"`
	NetRx     uint64  `json:"net_rx"` // bytes/s
	NetTx     uint64  `json:"net_tx"`
	NetRxSum  uint64  `json:"net_rx_sum"` // bytes since boot
	NetTxSum  uint64  `json:"net_tx_sum"`
	TCP       int     `json:"tcp"`
	UDP       int     `json:"udp"`
	Procs     int     `json:"procs"`
	Uptime    int64   `json:"uptime"`
}

type PingTarget struct {
	ID   string `json:"id"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

type PingResult struct {
	ID   string  `json:"id"`
	Ms   float64 `json:"ms"`   // average connect time of successful probes, 0 if none
	Loss float64 `json:"loss"` // 0..1
}

type HTTPCheck struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Method    string `json:"method"`
	TimeoutS  int    `json:"timeout_s"`
	ExpectMin int    `json:"expect_min"`
	ExpectMax int    `json:"expect_max"`
	Keyword   string `json:"keyword,omitempty"`
	IntervalS int    `json:"interval_s"`
}

type HTTPResult struct {
	ID       string  `json:"id"`
	OK       bool    `json:"ok"`
	Code     int     `json:"code"`
	Ms       float64 `json:"ms"`
	Err      string  `json:"err,omitempty"`
	CertDays int     `json:"cert_days"` // days until TLS cert expiry, -1 if not https
	At       int64   `json:"at"`
}

// Msg is the envelope for every control message. Only the fields relevant to T are set.
type Msg struct {
	T string `json:"t"`

	// agent -> server
	Ver      string       `json:"ver,omitempty"`
	Terminal bool         `json:"term,omitempty"` // agent's local allow_terminal
	Host     *HostInfo    `json:"host,omitempty"`
	State    *State       `json:"s,omitempty"`
	Ping     []PingResult `json:"ping,omitempty"`
	HTTP     []HTTPResult `json:"http,omitempty"`

	// server -> agent
	PingTargets  []PingTarget `json:"ping_targets,omitempty"`
	PingInterval int          `json:"ping_interval,omitempty"`
	HTTPChecks   []HTTPCheck  `json:"http_checks,omitempty"`
	SID          string       `json:"sid,omitempty"`
}

// Terminal control message sent by the browser (text frame); data flows as binary frames.
type TermCtl struct {
	T    string `json:"t"` // "resize"
	Cols uint16 `json:"c"`
	Rows uint16 `json:"r"`
}
