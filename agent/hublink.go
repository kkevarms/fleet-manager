package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kkevarms/fleet-manager/internal/buildinfo"
	"github.com/kkevarms/fleet-manager/internal/fsperm"
	"github.com/kkevarms/fleet-manager/internal/httpx"
	"github.com/kkevarms/fleet-manager/internal/proto"
)

// Version is what this agent reports to the hub. Release builds stamp it.
var Version = buildinfo.Version

// ---- the saved pairing ---------------------------------------------------------

// hubConfig is what `fleet-agent join` saves: where the hub is, the certificate
// to trust, and this rig's own key. It is a secret (the key lets anyone act as
// this rig), so it lives in a 0600 file in the private data folder.
type hubConfig struct {
	Hub         string    `json:"hub"`
	Fingerprint string    `json:"fingerprint"`
	RigID       string    `json:"rig_id"`
	RigKey      string    `json:"rig_key"`
	Joined      time.Time `json:"joined"`
}

func (c hubConfig) validate() error {
	if err := proto.ValidateHub(c.Hub, c.Fingerprint); err != nil {
		return err
	}
	if c.RigID == "" || len(c.RigKey) < 32 {
		return errors.New("the pairing is incomplete")
	}
	return nil
}

// fingerprint of the pairing, to notice when it is replaced by a new join.
func (c hubConfig) identity() string {
	sum := sha256.Sum256([]byte(c.Hub + "\x00" + c.RigID + "\x00" + c.RigKey))
	return hex.EncodeToString(sum[:])
}

func loadHubConfig(path string) (hubConfig, error) {
	var c hubConfig
	if err := fsperm.CheckSecretFile(path, "run: chmod 600 "+path); err != nil {
		return c, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("reading %s: %w", path, err)
	}
	if err := c.validate(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func saveHubConfig(path string, c hubConfig) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hub.json.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// ---- talking to the hub --------------------------------------------------------

var errPinMismatch = errors.New("the certificate at that address is not the one in your join code")

// pinnedClient talks HTTPS to exactly one certificate. There is no certificate
// authority involved: the hub makes its own certificate, and the join code
// carries its fingerprint. Redirects and proxies are refused, so neither the
// rig key nor the traffic can be steered somewhere else.
func pinnedClient(pin string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Chain and hostname checks are replaced by the pin below; a
			// self-made certificate would fail them by design.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 || !proto.FingerprintMatches(cs.PeerCertificates[0].Raw, pin) {
					return errPinMismatch
				}
				return nil
			},
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          2,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// plainText is hub-supplied text made safe to log or print: no control or
// invisible characters (which could forge log lines or drive the terminal), and
// a bounded length.
func plainText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "…"
	}
	return s
}

type hubError struct {
	Status int
	Msg    string
}

func (e *hubError) Error() string { return e.Msg }

// call POSTs JSON to the hub and decodes the JSON answer into out (if not nil).
func call(ctx context.Context, c *http.Client, hub, path string, headers map[string]string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(hub, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "fleet-agent/"+Version)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		msg := fmt.Sprintf("the hub answered %d", resp.StatusCode)
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			msg = plainText(e.Error, 200)
		}
		return &hubError{Status: resp.StatusCode, Msg: msg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out) // unknown fields allowed: a newer hub may add some
}

func thisHost() proto.Host {
	name, _ := os.Hostname()
	return proto.Host{Hostname: name, OS: runtime.GOOS, Arch: runtime.GOARCH, AgentVersion: Version}
}

// ---- fleet-agent join / leave ----------------------------------------------------

func joinCmd(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: fleet-agent join <join code>\nGet the code from the hub's dashboard: Add a rig.")
	}
	code, err := proto.ParseJoinCode(args[0])
	if err != nil {
		return err
	}
	root, err := defaultDataDir()
	if err != nil {
		return err
	}
	layout := newLayout(root)
	if err := layout.prepare(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := pinnedClient(code.FP, 25*time.Second)
	var resp proto.EnrollResponse
	err = call(ctx, client, code.Hub, proto.EnrollPath, nil, proto.EnrollRequest{Token: code.Token, Host: thisHost()}, &resp)
	switch {
	case errors.Is(err, errPinMismatch):
		return fmt.Errorf("%w. Something else is answering at %s. Nothing was saved.", err, code.Hub)
	case err != nil:
		var he *hubError
		if errors.As(err, &he) {
			return fmt.Errorf("the hub refused: %s", he.Msg)
		}
		return fmt.Errorf("cannot reach the hub at %s: %w\nCheck that the hub is running and that this computer can reach it.", code.Hub, err)
	}
	cfg := hubConfig{Hub: code.Hub, Fingerprint: code.FP, RigID: resp.RigID, RigKey: resp.RigKey, Joined: time.Now().UTC()}
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("the hub's answer was not usable: %w", err)
	}
	if err := saveHubConfig(layout.HubFile, cfg); err != nil {
		return fmt.Errorf("joined, but could not save the pairing: %w", err)
	}
	fmt.Fprintf(stdout, "Joined the hub at %s.\n\nPairing code: %s\nOpen the dashboard, check that the waiting rig shows the same pairing code, and press Accept.\nThe pairing is saved in %s.\nIf the agent is not running yet, start it with: fleet-agent\n", code.Hub, proto.PairingCode(cfg.RigKey), layout.HubFile)
	return nil
}

func leaveCmd(stdout io.Writer) error {
	root, err := defaultDataDir()
	if err != nil {
		return err
	}
	path := newLayout(root).HubFile
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("this rig is not paired with a hub (no %s)", path)
		}
		return err
	}
	fmt.Fprintln(stdout, "This rig no longer reports to a hub. Remove it from the hub's dashboard too, so its key stops working there.")
	if _, err := os.Stat(newLayout(root).PlanFile); err == nil {
		fmt.Fprintf(stdout, "It keeps what it was told to mine, and starts it again by itself after a restart. To stop that, press Stop on the rig's own dashboard, or delete %s.\n", newLayout(root).PlanFile)
	}
	return nil
}

// ---- the sync loop ---------------------------------------------------------------

const (
	minPoll        = 2 * time.Second
	maxPoll        = 60 * time.Second
	defaultPoll    = 5 * time.Second
	maxBackoff     = 60 * time.Second
	maxOpenResults = 100
	doneMemory     = 200
)

// hubLink keeps this rig in touch with its hub: it reports status, receives
// commands, runs them through the same checks as the local web page, and
// reports how they went. The agent always dials out; the hub never connects in.
type hubLink struct {
	srv *server

	mu      sync.Mutex
	blocked string // identity of a pairing the hub rejected
	pending []proto.CommandResult
	done    map[string]proto.CommandResult
	order   []string

	client    *http.Client
	clientFor string

	failing   bool
	backoff   time.Duration
	announced string         // last state logged: pending/accepted
	paired    string         // identity of the pairing last announced in the log
	cmdWG     sync.WaitGroup // commands still running, including ones given up on (tests wait for them)

	// GPU readings come from a background loop in a running agent, so a hung
	// GPU driver cannot stop the link (and with it the remote Stop button).
	gpuAsync bool
	gpuMu    sync.Mutex
	gpu      gpuSnapshot
	gpuReady chan struct{}
	gpuKick  chan struct{} // asks the watcher to read now
	logMu    sync.Mutex
	lastLog  time.Time
}

type gpuSnapshot struct {
	at   time.Time
	gpus []GPU
	err  error
}

func newHubLink(srv *server) *hubLink {
	return &hubLink{srv: srv, done: map[string]proto.CommandResult{}, gpuReady: make(chan struct{}), gpuKick: make(chan struct{}, 1)}
}

// smiDownFor is how long after an nvidia-smi timeout the agent does not try
// power-limit commands again.
var smiDownFor = 60 * time.Second

var (
	gpuEvery      = 4 * time.Second
	gpuStaleAfter = 30 * time.Second
	gpuFirstWait  = 3 * time.Second
)

// watchGPUs reads the GPUs on its own schedule and keeps the latest answer.
func (l *hubLink) watchGPUs(ctx context.Context, every time.Duration) {
	first := true
	for {
		gpus, err := collectGPUs()
		l.gpuMu.Lock()
		l.gpu = gpuSnapshot{at: time.Now(), gpus: gpus, err: err}
		l.gpuMu.Unlock()
		if first {
			first = false
			close(l.gpuReady)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		case <-l.gpuKick:
		}
	}
}

// refreshGPUs asks the watcher for a fresh reading and waits for it (at most
// wait). Without a running watcher there is nothing to refresh.
func (l *hubLink) refreshGPUs(wait time.Duration) {
	if !l.gpuAsync {
		return
	}
	asked := time.Now()
	select {
	case l.gpuKick <- struct{}{}:
	default:
	}
	deadline := asked.Add(wait)
	for time.Now().Before(deadline) {
		l.gpuMu.Lock()
		fresh := l.gpu.at.After(asked)
		l.gpuMu.Unlock()
		if fresh {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readGPUs is the latest GPU reading without waiting for nvidia-smi.
func (l *hubLink) readGPUs() ([]GPU, error) {
	if !l.gpuAsync {
		return collectGPUs()
	}
	select {
	case <-l.gpuReady:
	case <-time.After(gpuFirstWait):
		return nil, errors.New("waiting for the first GPU reading")
	}
	l.gpuMu.Lock()
	snap := l.gpu
	l.gpuMu.Unlock()
	if age := time.Since(snap.at); age > gpuStaleAfter {
		return nil, fmt.Errorf("GPU data is %d s old: nvidia-smi is not answering", int(age.Seconds()))
	}
	return snap.gpus, snap.err
}

func (l *hubLink) run(ctx context.Context) {
	l.gpuAsync = true
	go l.watchGPUs(ctx, gpuEvery)
	for {
		wait := l.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (l *hubLink) logf(format string, a ...any) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	if time.Since(l.lastLog) < time.Second {
		return
	}
	l.lastLog = time.Now()
	log.Printf("hub: "+format, a...)
}

// step does one check-in and returns how long to wait before the next.
func (l *hubLink) step(ctx context.Context) time.Duration {
	cfg, err := loadHubConfig(l.srv.layout.HubFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return defaultPoll // not paired (yet)
		}
		l.logf("cannot use the saved pairing: %v", err)
		return 30 * time.Second
	}
	if l.blocked != "" && cfg.identity() == l.blocked {
		return 10 * time.Second // the hub said no to this pairing; wait for a new join
	}
	l.blocked = ""
	if l.paired != cfg.identity() {
		l.paired = cfg.identity()
		log.Printf("hub: paired with %s; pairing code %s (the dashboard shows the same code next to this rig)", cfg.Hub, proto.PairingCode(cfg.RigKey))
	}
	if l.client == nil || l.clientFor != cfg.Fingerprint {
		l.client, l.clientFor = pinnedClient(cfg.Fingerprint, 30*time.Second), cfg.Fingerprint
	}

	req := proto.SyncRequest{Host: thisHost(), Status: l.status()}
	l.mu.Lock()
	req.Results = append(req.Results, l.pending...)
	l.mu.Unlock()

	var resp proto.SyncResponse
	err = call(ctx, l.client, cfg.Hub, proto.SyncPath,
		map[string]string{proto.RigIDHeader: cfg.RigID, "Authorization": "Bearer " + cfg.RigKey}, req, &resp)
	if err != nil {
		var he *hubError
		switch {
		case ctx.Err() != nil:
			return time.Second
		case errors.As(err, &he) && he.Status == http.StatusUnauthorized:
			l.blocked = cfg.identity()
			l.logf("the hub no longer recognises this rig (it may have been removed). Run `fleet-agent join` with a new code to pair again.")
			return 10 * time.Second
		case errors.Is(err, errPinMismatch):
			l.logf("%v. Not sending anything. If you rebuilt the hub, pair again with a new join code.", err)
		default:
			if !l.failing {
				l.logf("cannot reach the hub at %s: %v (will keep trying)", cfg.Hub, err)
			}
		}
		l.failing = true
		l.backoff = min(max(l.backoff*2, defaultPoll), maxBackoff)
		return l.backoff
	}
	if l.failing {
		l.logf("back in touch with the hub")
	}
	l.failing, l.backoff = false, 0

	// The hub has the results we sent: forget them.
	l.mu.Lock()
	l.pending = l.pending[min(len(req.Results), len(l.pending)):]
	l.mu.Unlock()

	if resp.State != l.announced {
		l.announced = resp.State
		if resp.State == proto.StatePending {
			l.logf("waiting for the owner to accept this rig on the hub's dashboard")
		} else {
			l.logf("accepted by the hub")
		}
	}

	if len(resp.Commands) > 0 {
		for i, cmd := range resp.Commands {
			if i >= 5 {
				break
			}
			l.addResult(l.execute(cmd))
		}
		return time.Second // report the outcome quickly
	}
	return clampPoll(resp.PollSeconds)
}

func clampPoll(secs int) time.Duration {
	d := time.Duration(secs) * time.Second
	if d == 0 {
		return defaultPoll
	}
	return min(max(d, minPoll), maxPoll)
}

func (l *hubLink) status() proto.Status {
	host, _ := os.Hostname()
	st := proto.Status{Hostname: host}
	gpus, err := l.readGPUs()
	if err != nil {
		st.GPUError = plainText(err.Error(), 300)
	}
	for _, g := range gpus {
		st.GPUs = append(st.GPUs, proto.GPU(g))
	}
	for _, m := range listRunningMiners() {
		st.Miners = append(st.Miners, proto.Miner{Miner: m.Miner, Pid: m.Pid, Alive: m.Alive})
	}
	return st
}

func (l *hubLink) addResult(r proto.CommandResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending = append(l.pending, r)
	if len(l.pending) > maxOpenResults {
		l.pending = l.pending[len(l.pending)-maxOpenResults:]
	}
}

// execute runs one command. The hub delivers at least once, so a command seen
// before is answered from memory instead of being run again.
func (l *hubLink) execute(cmd proto.Command) proto.CommandResult {
	l.mu.Lock()
	if r, ok := l.done[cmd.ID]; ok {
		l.mu.Unlock()
		return r
	}
	l.mu.Unlock()

	res := proto.CommandResult{ID: cmd.ID}
	detail, err := l.runWithTimeout(cmd)
	if err != nil {
		res.Detail = userMessage(err)
		log.Printf("hub: command %s failed: %s", logID(cmd), res.Detail)
	} else {
		res.OK, res.Detail = true, detail
		log.Printf("hub: command %s done", logID(cmd))
	}

	l.mu.Lock()
	l.done[cmd.ID] = res
	l.order = append(l.order, cmd.ID)
	if len(l.order) > doneMemory {
		delete(l.done, l.order[0])
		l.order = l.order[1:]
	}
	l.mu.Unlock()
	return res
}

// commandTimeout bounds one command, so a stuck GPU driver (power limits go
// through nvidia-smi) cannot freeze the link. The command may still finish in
// the background; the dashboard is told it did not finish in time.
var commandTimeout = 60 * time.Second

func (l *hubLink) runWithTimeout(cmd proto.Command) (string, error) {
	type outcome struct {
		detail string
		err    error
	}
	ch := make(chan outcome, 1)
	l.cmdWG.Add(1)
	go func() {
		defer l.cmdWG.Done()
		d, e := l.runCommand(cmd)
		ch <- outcome{d, e}
	}()
	select {
	case o := <-ch:
		return o.detail, o.err
	case <-time.After(commandTimeout):
		return "", fmt.Errorf("it did not finish within %d s (a stuck GPU driver can cause that); it may still complete", int(commandTimeout.Seconds()))
	}
}

func logID(cmd proto.Command) string {
	return fmt.Sprintf("%q (%q)", plainText(cmd.ID, 24), plainText(cmd.Type, 24))
}

// userMessage is an error's text, trimmed to what fits on a dashboard.
func userMessage(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return plainText(he.Msg, 300)
	}
	return plainText(err.Error(), 300)
}

func (l *hubLink) runCommand(cmd proto.Command) (string, error) {
	switch cmd.Type {
	case proto.CmdApplyPlan:
		return l.applyPlan(cmd.Plan)
	case proto.CmdStopMiners:
		l.srv.minerMu.Lock()
		defer l.srv.minerMu.Unlock()
		n, err := stopAllMiners(8 * time.Second)
		// A stop means the rig should stay idle, also after a restart, whether or
		// not anything could be killed.
		planned, note := l.srv.forgetAllPlans()
		if err != nil {
			return "", err
		}
		var detail string
		if n == 0 {
			detail = "the agent had no miner of its own to stop (it cannot stop one started by hand, or before the agent last restarted)"
		} else {
			detail = fmt.Sprintf("stopped %d miner(s)", n)
		}
		if planned > 0 {
			detail += ". Nothing will start again after a restart"
		}
		if note != "" {
			detail += ". Note: " + note
		}
		return detail, nil
	case proto.CmdSetPowerLimit:
		// A wedged driver makes every call cost the full timeout; a Stop queued
		// behind several of these must not wait for each one in turn.
		if smiRecentlyTimedOut(smiDownFor) {
			return "", fmt.Errorf("nvidia-smi did not answer a moment ago, so this was not tried. Check the GPU driver on the rig, then send it again")
		}
		if err := setPowerLimit(cmd.GPUIndex, cmd.Watts); err != nil {
			return "", err
		}
		l.refreshGPUs(3 * time.Second) // the next check-in should show the new limit, not the one from before
		return fmt.Sprintf("GPU %d power limit set to %d W", cmd.GPUIndex, cmd.Watts), nil
	default:
		return "", fmt.Errorf("this agent does not know the command %q (update it)", plainText(cmd.Type, 32))
	}
}

func (l *hubLink) applyPlan(p *proto.Plan) (string, error) {
	if p == nil {
		return "", errors.New("the command had no plan")
	}
	req := FlightSheetRequest{
		Miner: p.Miner, Algo: p.Algo, PoolURL: p.PoolURL, Worker: p.Worker,
		Wallet: WalletInput{Primary: p.Wallet.Primary, Secondary: p.Wallet.Secondary, AccessToken: p.Wallet.AccessToken},
	}
	l.srv.minerMu.Lock()
	defer l.srv.minerMu.Unlock()
	// Check everything before touching what is running: a plan that cannot
	// start must not take down a rig that is mining.
	ps, err := l.srv.prepareSheet(req)
	if err != nil {
		return "", err
	}
	if ps.res.Mode != "cli_args" {
		// The agent only edits this miner's config; it never started the miner,
		// so it must not stop the ones it did start for some other plan.
		if _, err := l.srv.runSheet(ps, "from hub"); err != nil {
			return "", err
		}
		return fmt.Sprintf("updated the %s config. The agent does not restart this miner: restart it on the rig to use the new settings", ps.profile.DisplayName), nil
	}
	if _, err := stopAllMiners(8 * time.Second); err != nil {
		return "", err
	}
	// The new plan replaces the old one: this rig now mines one thing.
	l.srv.forgetAllPlans()
	out, err := l.srv.runSheet(ps, "from hub")
	if err != nil {
		return "", err
	}
	// A miner that starts and dies at once (a bad pool, wallet or flag) is a
	// failed plan, not a started one.
	if !stillRunning(ps.profile.ID, startCheck) {
		return "", fmt.Errorf("%s started and then stopped straight away. Check the plan (pool, wallet, algorithm) and the miner's log: %v", ps.profile.DisplayName, out["log"])
	}
	pid, _ := out["pid"].(int)
	detail := fmt.Sprintf("started %s (process %d)", ps.profile.DisplayName, pid)
	// Saved only now that it has stayed up, so a plan that cannot work is not
	// tried again at every restart.
	if note := l.srv.rememberPlan(req); note != "" {
		detail += ". Note: " + note
	}
	return detail, nil
}

// startCheck is how long a newly started miner must stay up to count as started.
var startCheck = 1500 * time.Millisecond

// stillRunning reports whether miner is alive after waiting d.
func stillRunning(miner string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		alive := false
		for _, m := range listRunningMiners() {
			if m.Miner == miner && m.Alive {
				alive = true
			}
		}
		if !alive {
			return false
		}
		if !time.Now().Before(deadline) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stopAllMiners stops every miner this agent started and waits for them to
// exit. It returns how many it stopped.
func stopAllMiners(wait time.Duration) (int, error) {
	var names []string
	for _, m := range listRunningMiners() {
		if m.Alive {
			names = append(names, m.Miner)
		}
	}
	stopped := 0
	for _, n := range names {
		if err := stopMinerProcess(n); err == nil {
			stopped++
		}
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		alive := false
		for _, m := range listRunningMiners() {
			alive = alive || m.Alive
		}
		if !alive {
			return stopped, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return stopped, errors.New("a miner did not stop in time")
}
