// Package proto is the wire format between a rig's agent and the hub, plus the
// join code that pairs them.
//
// The connection is always opened by the agent (outbound) and speaks plain
// HTTPS JSON, so the same protocol works over a LAN today and through a hosted
// relay later: a relay is just a hub at another address.
package proto

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Version of the agent/hub wire protocol.
const Version = 1

// Paths on the hub that agents call.
const (
	EnrollPath  = "/agent/v1/enroll"
	SyncPath    = "/agent/v1/sync"
	RigIDHeader = "X-Rig-ID"
)

// ---- join code -------------------------------------------------------------

// A join code carries everything a rig needs to find and trust the hub: where
// it is, the SHA-256 of its certificate (so no certificate authority is
// needed), and a single-purpose enrollment token. It contains no long-lived
// secret: the token is short-lived, limited in uses, and only lets a rig ask to
// join; the owner still has to accept it.
type JoinCode struct {
	V     int    `json:"v"`
	Hub   string `json:"hub"`   // https://host:port
	FP    string `json:"fp"`    // hex SHA-256 of the hub certificate (DER)
	Token string `json:"token"` // enrollment token
}

const joinPrefix = "FM1."

var (
	fpRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	tokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
)

func (c JoinCode) Validate() error {
	if c.V != 1 {
		return fmt.Errorf("unsupported join code version %d", c.V)
	}
	if err := ValidateHub(c.Hub, c.FP); err != nil {
		return err
	}
	if !tokenRe.MatchString(c.Token) {
		return fmt.Errorf("the enrollment token is malformed")
	}
	return nil
}

// ValidateHub checks a hub address and certificate fingerprint, whether they
// come from a join code or from the file a rig saved.
func ValidateHub(hub, fp string) error {
	u, err := url.Parse(hub)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" && u.Path != "/" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("the hub address %q is not a plain https://host:port", hub)
	}
	if !fpRe.MatchString(fp) {
		return fmt.Errorf("the certificate fingerprint is not 64 hex characters")
	}
	return nil
}

func (c JoinCode) Encode() string {
	b, _ := json.Marshal(c)
	return joinPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseJoinCode accepts what Encode produced, tolerating the whitespace and
// quotes a copy-paste tends to add.
func ParseJoinCode(s string) (JoinCode, error) {
	s = strings.Trim(strings.TrimSpace(s), `"'`)
	if len(s) > 2048 {
		return JoinCode{}, fmt.Errorf("that is too long to be a join code")
	}
	if !strings.HasPrefix(s, joinPrefix) {
		return JoinCode{}, fmt.Errorf("a join code starts with %s: copy it from the hub's Add rig dialog", joinPrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, joinPrefix))
	if err != nil {
		return JoinCode{}, fmt.Errorf("the join code is damaged (it may have been cut short when copied)")
	}
	var c JoinCode
	if err := json.Unmarshal(raw, &c); err != nil {
		return JoinCode{}, fmt.Errorf("the join code is damaged")
	}
	if err := c.Validate(); err != nil {
		return JoinCode{}, err
	}
	return c, nil
}

// Fingerprint is the pin form of a certificate: lowercase hex SHA-256 of its DER.
func Fingerprint(certDER []byte) string {
	sum := sha256.Sum256(certDER)
	return hex.EncodeToString(sum[:])
}

// FingerprintMatches compares in constant time.
func FingerprintMatches(certDER []byte, pin string) bool {
	return subtle.ConstantTimeCompare([]byte(Fingerprint(certDER)), []byte(pin)) == 1
}

// ---- messages --------------------------------------------------------------

type GPU struct {
	Index       int     `json:"index"`
	Name        string  `json:"name"`
	TempC       float64 `json:"temp_c"`
	PowerW      float64 `json:"power_w"`
	PowerLimitW float64 `json:"power_limit_w"`
	ClockMHz    int     `json:"clock_mhz"`
	MemClockMHz int     `json:"mem_clock_mhz"`
	UtilPct     int     `json:"util_pct"`
}

// Miner is a miner process the agent started.
type Miner struct {
	Miner string `json:"miner"`
	Pid   int    `json:"pid"`
	Alive bool   `json:"alive"`
}

// Status is what a rig reports about itself on every sync.
type Status struct {
	Hostname string  `json:"hostname"`
	GPUs     []GPU   `json:"gpus"`
	Miners   []Miner `json:"miners"`
	// GPUError says why no GPU data is available (no NVIDIA driver, for example).
	GPUError string `json:"gpu_error,omitempty"`
}

type Wallet struct {
	Primary     string `json:"primary"`
	Secondary   string `json:"secondary"`
	AccessToken string `json:"access_token"`
}

// Plan is a mining plan: what to mine, where, for whom. It is the flight sheet
// the agent already understands, and carries no file paths.
type Plan struct {
	Miner   string `json:"miner"`
	Algo    string `json:"algo"`
	PoolURL string `json:"pool_url"`
	Worker  string `json:"worker"`
	Wallet  Wallet `json:"wallet"`
}

// Command types a hub can send.
const (
	CmdApplyPlan     = "apply_plan"
	CmdStopMiners    = "stop_miners"
	CmdSetPowerLimit = "set_power_limit"
)

type Command struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Plan     *Plan  `json:"plan,omitempty"`
	GPUIndex int    `json:"gpu_index,omitempty"`
	Watts    int    `json:"watts,omitempty"`
}

type CommandResult struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"` // what happened, or why it failed
}

type Host struct {
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agent_version"`
}

type EnrollRequest struct {
	Token string `json:"token"`
	Host  Host   `json:"host"`
}

type EnrollResponse struct {
	RigID       string `json:"rig_id"`
	RigKey      string `json:"rig_key"`
	PollSeconds int    `json:"poll_seconds"`
}

type SyncRequest struct {
	Host    Host            `json:"host"`
	Status  Status          `json:"status"`
	Results []CommandResult `json:"results,omitempty"`
}

const (
	StatePending  = "pending"  // waiting for the owner to accept
	StateAccepted = "accepted" // will receive commands
)

type SyncResponse struct {
	State       string    `json:"state"`
	Commands    []Command `json:"commands,omitempty"`
	PollSeconds int       `json:"poll_seconds"`
}

// PairingCode is a short code both sides can show so the owner can tell which
// computer is which when accepting a rig: the agent prints it when it joins and
// the dashboard shows it on the waiting rig. It is derived from the rig's key,
// which only that computer and the hub hold (the hub keeps a SHA-256 of it), so
// a look-alike that joined with the same hostname cannot show the same code.
func PairingCode(rigKey string) string {
	sum := sha256.Sum256([]byte(rigKey))
	return PairingCodeFromDigest(hex.EncodeToString(sum[:]))
}

// PairingCodeFromDigest is PairingCode for a hub that stores the hex SHA-256 of
// the key instead of the key.
func PairingCodeFromDigest(hexDigest string) string {
	d := strings.ToUpper(hexDigest)
	if len(d) < 6 {
		return ""
	}
	return d[:3] + "-" + d[3:6]
}
