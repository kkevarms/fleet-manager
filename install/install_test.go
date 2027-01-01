//go:build !windows

package install

// These tests run install.sh for real, as a person would (the script comes in
// on standard input, like "curl ... | sudo sh -s -- hub"), against release
// files built from this source and the real hub and agent programs. Only
// systemd is a stand-in (fakes_test.go), and the install folders are
// temporary ones, so nothing outside the test's own folder is touched.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const buildinfoPkg = "github.com/kkevarms/fleet-manager/internal/buildinfo"

var (
	repoRoot  string
	scriptSrc []byte
	scriptDir string // where install.sh lives

	releasesMu sync.Mutex
	releases   = map[string]string{} // version -> folder of release files
	workDir    string
)

func TestMain(m *testing.M) {
	code := 1
	defer func() { os.Exit(code) }()
	_, file, _, _ := runtime.Caller(0)
	scriptDir = filepath.Dir(file)
	repoRoot = filepath.Dir(scriptDir)
	var err error
	if scriptSrc, err = os.ReadFile(filepath.Join(scriptDir, "install.sh")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	if workDir, err = os.MkdirTemp("", "fleetrel"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	defer os.RemoveAll(workDir)
	code = m.Run()
}

func assetArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "amd64"
	case "arm64":
		return "arm64"
	}
	return ""
}

func needLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" || assetArch() == "" {
		t.Skip("the Linux installer is tested on Linux (amd64 or arm64)")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
}

func needBuild(t *testing.T) {
	t.Helper()
	needLinux(t)
	if testing.Short() {
		t.Skip("builds and runs the real programs")
	}
}

// release builds the hub and agent into a folder laid out like a GitHub
// release (programs plus SHA256SUMS) and returns its path.
func release(t *testing.T, version string) string {
	t.Helper()
	releasesMu.Lock()
	defer releasesMu.Unlock()
	if dir, ok := releases[version]; ok {
		return dir
	}
	dir := filepath.Join(workDir, "release-"+version)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sums strings.Builder
	for _, prog := range []string{"agent", "hub"} {
		name := "fleet-" + prog + "-linux-" + assetArch()
		out := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags", "-s -w -X "+buildinfoPkg+".Version="+version, "-o", out, "./"+prog)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building %s: %v\n%s", prog, err, b)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	releases[version] = dir
	return dir
}

// copyRelease makes a folder that can be tampered with: the programs are links
// to the real ones until a test replaces one.
func copyRelease(t *testing.T, from string) string {
	t.Helper()
	dir, err := os.MkdirTemp(workDir, "tamper")
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(from)
	for _, e := range entries {
		if err := os.Symlink(filepath.Join(from, e.Name()), filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

type sandbox struct {
	t                                             *testing.T
	root                                          string
	bin, libexec, units, conf, agentData, hubData string
	fakeBin, state, tmp                           string
	hubPort, agentPort                            int
	baseURL                                       string
	extra                                         []string
	userName                                      string
	realUser                                      bool
}

// newSandbox makes empty install folders and a fake systemd, aimed at the
// release in relDir. Nothing outside root is touched.
func newSandbox(t *testing.T, relDir string) *sandbox {
	t.Helper()
	needLinux(t)
	root, err := os.MkdirTemp("", "fleetinst")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	cur, err := user.Current()
	if err != nil {
		t.Skip("cannot tell the current user")
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`).MatchString(cur.Username) {
		t.Skipf("user name %q is not one the installer accepts for the hub's user", cur.Username)
	}
	s := &sandbox{
		t: t, root: root, userName: cur.Username,
		bin: root + "/usr/bin", libexec: root + "/usr/libexec/fleet-manager", units: root + "/etc/systemd/system",
		conf: root + "/etc/fleet-manager", agentData: root + "/var/lib/fleet-agent", hubData: root + "/var/lib/fleet-hub",
		fakeBin: root + "/fake", state: root + "/state", tmp: root + "/tmp",
		hubPort: freePort(t), agentPort: freePort(t),
		baseURL: "file://" + relDir,
	}
	for _, d := range []string{s.fakeBin, s.state, s.tmp, root + "/home", s.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._/-]+$`).MatchString(root) {
		t.Skipf("temporary folder %q has characters the installer does not accept in paths", root)
	}
	for name, body := range map[string]string{"systemctl": fakeSystemctl, "runuser": fakeRunuser, "journalctl": fakeJournalctl} {
		if err := os.WriteFile(filepath.Join(s.fakeBin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(s.stopAll)
	s.useRealHubUser()
	return s
}

// useRealHubUser, when the tests run as root and were asked to
// (FLEET_INSTALLER_TEST_USERS=1), has the installer create a real hub user, as
// it does on a real computer, so the hub can be seen running as somebody
// other than root. It is opt-in because it adds a user to this computer.
func (s *sandbox) useRealHubUser() {
	if os.Geteuid() != 0 || os.Getenv("FLEET_INSTALLER_TEST_USERS") != "1" {
		return
	}
	if _, err := exec.LookPath("setpriv"); err != nil {
		s.t.Skip("no setpriv")
	}
	s.userName = fmt.Sprintf("fleetit%d", os.Getpid()%100000)
	s.realUser = true
	if err := os.Chmod(s.root, 0o755); err != nil {
		s.t.Fatal(err)
	}
	s.setEnv("FAKE_REAL_USERS=1")
	s.t.Cleanup(func() {
		s.stopAll() // the user cannot be removed while its programs run
		exec.Command("userdel", s.userName).Run()
		exec.Command("groupdel", s.userName).Run()
	})
}

func (s *sandbox) env() []string {
	env := []string{
		"PATH=" + s.fakeBin + ":" + os.Getenv("PATH"),
		"HOME=" + s.root + "/home",
		"TMPDIR=" + s.tmp,
		"LANG=C",
		"FAKE_STATE=" + s.state,
		"FLEET_BASE_URL=" + s.baseURL,
		"FLEET_BIN_DIR=" + s.bin,
		"FLEET_LIBEXEC_DIR=" + s.libexec,
		"FLEET_UNIT_DIR=" + s.units,
		"FLEET_CONF_DIR=" + s.conf,
		"FLEET_AGENT_DATA=" + s.agentData,
		"FLEET_HUB_DATA=" + s.hubData,
		"FLEET_HUB_USER=" + s.userName,
		"FLEET_SYSTEMD=yes",
		"FLEET_NO_ROOT_CHECK=1",
		fmt.Sprintf("FLEET_HUB_ADDR=127.0.0.1:%d", s.hubPort),
		fmt.Sprintf("FLEET_AGENT_ADDR=127.0.0.1:%d", s.agentPort),
	}
	return append(env, s.extra...)
}

// setEnv adds or replaces one environment setting for later runs.
func (s *sandbox) setEnv(kv string) {
	key := kv[:strings.Index(kv, "=")+1]
	for i, e := range s.extra {
		if strings.HasPrefix(e, key) {
			s.extra[i] = kv
			return
		}
	}
	s.extra = append(s.extra, kv)
}

// runShell feeds script to "shell -s -- args", the way curl | sudo sh does.
func (s *sandbox) runShell(shell string, script []byte, args ...string) (string, error) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	// a later setting wins, so extras can override the defaults
	cmd := exec.CommandContext(ctx, shell, append([]string{"-s", "--"}, args...)...)
	cmd.Env = dedupe(s.env())
	cmd.Stdin = bytes.NewReader(script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	return out.String(), err
}

func dedupe(env []string) []string {
	last := map[string]int{}
	for i, e := range env {
		last[e[:strings.Index(e, "=")]] = i
	}
	var out []string
	for i, e := range env {
		if last[e[:strings.Index(e, "=")]] == i {
			out = append(out, e)
		}
	}
	return out
}

func (s *sandbox) run(args ...string) (string, error) {
	s.t.Helper()
	return s.runShell("sh", scriptSrc, args...)
}

func (s *sandbox) mustRun(args ...string) string {
	s.t.Helper()
	out, err := s.run(args...)
	if err != nil {
		s.t.Fatalf("install.sh %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (s *sandbox) mustFail(want string, args ...string) string {
	s.t.Helper()
	out, err := s.run(args...)
	if err == nil {
		s.t.Fatalf("install.sh %s should have failed:\n%s", strings.Join(args, " "), out)
	}
	if want != "" && !strings.Contains(out, want) {
		s.t.Fatalf("install.sh %s failed, but not with %q:\n%s", strings.Join(args, " "), want, out)
	}
	return out
}

func (s *sandbox) calls() []string {
	b, _ := os.ReadFile(filepath.Join(s.state, "calls.log"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (s *sandbox) countCalls(prefix string) int {
	n := 0
	for _, c := range s.calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// stopAll stops the programs the fake systemd started, and only those.
func (s *sandbox) stopAll() {
	files, _ := filepath.Glob(filepath.Join(s.state, "*.pid"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 1 {
			continue
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if !bytes.Contains(cmdline, []byte(s.root)) {
			continue // not ours any more
		}
		syscall.Kill(pid, syscall.SIGTERM)
		for i := 0; i < 50; i++ {
			if syscall.Kill(pid, 0) != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// nothingInstalled fails if the install folders hold anything at all, or a
// temporary folder or half-written file was left behind.
func (s *sandbox) nothingInstalled() {
	s.t.Helper()
	for _, d := range []string{s.bin, s.libexec, s.units, s.conf, s.agentData, s.hubData} {
		entries, err := os.ReadDir(d)
		if err == nil && len(entries) > 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			s.t.Errorf("%s should be empty but holds %v", d, names)
		}
	}
	s.noLeftovers()
}

func (s *sandbox) noLeftovers() {
	s.t.Helper()
	entries, _ := os.ReadDir(s.tmp)
	for _, e := range entries {
		s.t.Errorf("the installer left %s in its temporary folder", e.Name())
	}
	for _, d := range []string{s.bin, s.libexec, s.units, s.conf} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if strings.Contains(e.Name(), ".new.") {
				s.t.Errorf("half-written file left behind: %s/%s", d, e.Name())
			}
		}
	}
}

// ---- talking to the hub the installer set up --------------------------------

type dash struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newDash(t *testing.T, base string) *dash {
	jar, _ := cookiejar.New(nil)
	return &dash{t: t, base: base, c: &http.Client{
		Jar: jar, Timeout: 20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, // the browser's one-time warning
	}}
}

func (d *dash) do(method, path string, body any) (int, map[string]any) {
	d.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else if method != "GET" {
		rd = strings.NewReader("{}")
	}
	req, _ := http.NewRequest(method, d.base+path, rd)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.c.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(data, &m)
	return resp.StatusCode, m
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// ---- the whole story ---------------------------------------------------------

func TestHubThenRigEndToEnd(t *testing.T) {
	needBuild(t)
	rel := release(t, "v9.9.9")
	s := newSandbox(t, rel)

	// 1. set up the hub
	out := s.mustRun("hub")
	hubURL := fmt.Sprintf("https://127.0.0.1:%d", s.hubPort)
	for _, want := range []string{"Installing fleet-hub v9.9.9", "Open   " + hubURL, "The hub is running"} {
		if !strings.Contains(out, want) {
			t.Errorf("hub install output lacks %q:\n%s", want, out)
		}
	}
	m := regexp.MustCompile(`Enter the setup code\s+(\S+)\s+and choose a password`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no setup code in the output:\n%s", out)
	}
	setupCode := m[1]

	if got := mode(t, filepath.Join(s.libexec, "fleet-hub")); got != 0o755 {
		t.Errorf("hub program mode %v", got)
	}
	if got := mode(t, filepath.Join(s.bin, "fleet-hub")); got != 0o755 {
		t.Errorf("hub wrapper mode %v", got)
	}
	if got := mode(t, filepath.Join(s.units, "fleet-hub.service")); got != 0o644 {
		t.Errorf("unit mode %v", got)
	}
	if got := mode(t, s.hubData); got != 0o700 {
		t.Errorf("hub data folder mode %v, want 0700", got)
	}
	unit := readFile(t, filepath.Join(s.units, "fleet-hub.service"))
	for _, want := range []string{
		"User=" + s.userName, "ExecStart=" + s.libexec + "/fleet-hub run", "Environment=FLEET_HUB_DATA=" + s.hubData,
		"ReadWritePaths=" + s.hubData, "NoNewPrivileges=yes", "ProtectSystem=strict", "CapabilityBoundingSet=\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("hub unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "User=root") && s.userName != "root" {
		t.Errorf("hub must not run as root:\n%s", unit)
	}
	if !strings.Contains(readFile(t, filepath.Join(s.conf, "hub.env")), "#FLEET_HUB_ADVERTISE") {
		t.Errorf("no settings file for the hub")
	}
	s.noLeftovers()
	if s.realUser {
		// the hub runs as its own user, not root, and that user owns its data
		u, err := user.Lookup(s.userName)
		if err != nil {
			t.Fatalf("the installer did not create the hub's user: %v", err)
		}
		uid, _ := strconv.Atoi(u.Uid)
		if got := processUID(t, filepath.Join(s.state, "fleet-hub.service.pid")); got != uid || got == 0 {
			t.Errorf("the hub runs as uid %d, want %d (not root)", got, uid)
		}
		info, err := os.Stat(s.hubData)
		if err != nil || int(info.Sys().(*syscall.Stat_t).Uid) != uid {
			t.Errorf("hub data folder is not owned by the hub's user: %v %v", info, err)
		}
		if info, _ := os.Stat(filepath.Join(s.libexec, "fleet-hub")); info == nil || info.Sys().(*syscall.Stat_t).Uid != 0 {
			t.Errorf("the hub program must belong to root, so the hub's user cannot replace it")
		}
	}

	// 2. the setup code printed by the installer works, and the dashboard's
	// "Add a rig" gives a command that points at the same release
	d := newDash(t, hubURL)
	if code, _ := d.do("GET", "/api/state", nil); code != 401 {
		t.Fatalf("dashboard open without signing in: %d", code)
	}
	if code, m := d.do("POST", "/api/setup", map[string]string{"code": setupCode, "password": "correct horse battery"}); code != 200 {
		t.Fatalf("the installer's setup code was refused: %d %v", code, m)
	}
	_, enr := d.do("POST", "/api/enrollments", map[string]int{"uses": 2, "minutes": 30})
	joinCode, _ := enr["code"].(string)
	if !strings.HasPrefix(joinCode, "FM1.") {
		t.Fatalf("no join code: %v", enr)
	}
	if c, _ := enr["command"].(string); !strings.Contains(c, "install.sh") || !strings.Contains(c, joinCode) {
		t.Errorf("the dashboard's command is not the installer line: %q", c)
	}

	// 3. set up a rig with the join code, exactly as the dashboard says
	out = s.mustRun("agent", "--join", joinCode)
	pairing := regexp.MustCompile(`Pairing code:\s+([0-9A-Z]{3}-[0-9A-Z]{3})`).FindStringSubmatch(out)
	if pairing == nil {
		t.Fatalf("no pairing code in the output:\n%s", out)
	}
	for _, want := range []string{"Installing fleet-agent v9.9.9", "The agent is running", "check that the waiting rig shows the pairing code"} {
		if !strings.Contains(out, want) {
			t.Errorf("agent install output lacks %q:\n%s", want, out)
		}
	}
	if got := mode(t, filepath.Join(s.bin, "fleet-agent")); got != 0o755 {
		t.Errorf("agent program mode %v", got)
	}
	agentUnit := readFile(t, filepath.Join(s.units, "fleet-agent.service"))
	for _, want := range []string{"ExecStart=" + s.bin + "/fleet-agent run", "Environment=FLEET_AGENT_DATA=" + s.agentData, "Restart=always", "NoNewPrivileges=yes"} {
		if !strings.Contains(agentUnit, want) {
			t.Errorf("agent unit lacks %q:\n%s", want, agentUnit)
		}
	}
	if got := mode(t, filepath.Join(s.agentData, "hub.json")); got != 0o600 {
		t.Errorf("the saved pairing must be private, mode %v", got)
	}
	s.noLeftovers()

	// 4. the running agent (started from the unit file) shows up on the dashboard
	// waiting, with the same pairing code the installer printed
	var rig map[string]any
	waitFor(t, "the rig to appear on the dashboard", 30*time.Second, func() bool {
		_, st := d.do("GET", "/api/state", nil)
		rigs, _ := st["rigs"].([]any)
		if len(rigs) == 1 {
			rig = rigs[0].(map[string]any)
			return rig["online"] == true
		}
		return false
	})
	if rig["state"] != "pending" || rig["pairing_code"] != pairing[1] {
		t.Errorf("rig on the dashboard: state %v pairing %v, installer said %s", rig["state"], rig["pairing_code"], pairing[1])
	}

	// 5. running the same line again changes nothing and interrupts nothing,
	// and the owner's own settings survive it
	custom := "# my settings\nFLEET_AGENT_ADDR=127.0.0.1:" + strconv.Itoa(s.agentPort) + "\n"
	for _, name := range []string{"agent.env", "hub.env"} {
		if err := os.WriteFile(filepath.Join(s.conf, name), []byte(custom), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	restarts := s.countCalls("restart fleet-agent.service")
	again := s.mustRun("agent")
	if !strings.Contains(again, "already installed") || !strings.Contains(again, "paired with a hub already") || strings.Contains(again, "paste the command") {
		t.Errorf("second run should say it is already done, and not ask to pair again:\n%s", again)
	}
	if n := s.countCalls("restart fleet-agent.service"); n != restarts {
		t.Errorf("an unchanged agent was restarted (%d -> %d restarts)", restarts, n)
	}
	// a rig the hub forgot joins again with a new code, without leaving first,
	// and the same code a second time changes nothing
	_, enr2 := d.do("POST", "/api/enrollments", map[string]int{"uses": 1, "minutes": 30})
	code2, _ := enr2["code"].(string)
	pairedBefore := readFile(t, filepath.Join(s.agentData, "hub.json"))
	re := s.mustRun("agent", "--join", code2)
	if !strings.Contains(re, "paired before") || !strings.Contains(re, "Pairing code:") || strings.Contains(re, "not running yet") {
		t.Errorf("a paired rig should join again with a new code:\n%s", re)
	}
	if readFile(t, filepath.Join(s.agentData, "hub.json")) == pairedBefore {
		t.Error("joining again kept the old pairing")
	}
	pairedAfter := readFile(t, filepath.Join(s.agentData, "hub.json"))
	stale := s.mustRun("agent", "--join", code2)
	if !strings.Contains(stale, "That code did not work") || !strings.Contains(stale, "forgotten") {
		t.Errorf("a code that does not work should be explained, without failing the install:\n%s", stale)
	}
	if readFile(t, filepath.Join(s.agentData, "hub.json")) != pairedAfter {
		t.Error("a code that did not work changed the pairing")
	}
	if n := s.countCalls("restart fleet-agent.service"); n != restarts {
		t.Errorf("pairing again must not restart the agent (%d -> %d)", restarts, n)
	}
	// and the hub, once it has a password, does not hand out a new setup code
	hubAgain := s.mustRun("hub")
	if strings.Contains(hubAgain, "setup code") && !strings.Contains(hubAgain, "Sign in with your password") {
		t.Errorf("a hub with a password offered a setup code:\n%s", hubAgain)
	}
	if !strings.Contains(hubAgain, "already installed") {
		t.Errorf("second hub run should say it is already installed:\n%s", hubAgain)
	}
	for _, name := range []string{"agent.env", "hub.env"} {
		if got := readFile(t, filepath.Join(s.conf, name)); got != custom {
			t.Errorf("running the installer again overwrote the owner's settings in %s:\n%s", name, got)
		}
	}
	s.noLeftovers()

	// 6. an update: a newer release replaces the program and restarts the
	// service, but keeps the pairing and the data
	s.baseURL = "file://" + release(t, "v9.9.10")
	up := s.mustRun("agent")
	if !strings.Contains(up, "Updating fleet-agent v9.9.9 to v9.9.10") || !strings.Contains(up, "A miner it started stops with it") {
		t.Errorf("update output:\n%s", up)
	}
	if n := s.countCalls("restart fleet-agent.service"); n != restarts+1 {
		t.Errorf("the update should restart the agent once: %d -> %d", restarts, n)
	}
	if !exists(filepath.Join(s.agentData, "hub.json")) {
		t.Error("the update lost the pairing")
	}
	if v, err := exec.Command(filepath.Join(s.bin, "fleet-agent"), "version").Output(); err != nil || strings.TrimSpace(string(v)) != "fleet-agent v9.9.10" {
		t.Errorf("installed version after update: %q %v", v, err)
	}
	if !strings.Contains(up, "no saved plan") {
		t.Errorf("an agent with nothing saved cannot promise to start its miner again:\n%s", up)
	}
	s.noLeftovers()

	// 6b. once the agent has saved a plan, the update says it will start it again
	if err := os.WriteFile(filepath.Join(s.agentData, "plan.json"), []byte(`{"v":1,"miners":{}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.baseURL = "file://" + release(t, "v9.9.11")
	up2 := s.mustRun("agent")
	if !strings.Contains(up2, "A miner it started stops with it") || !strings.Contains(up2, "from its saved plan") || strings.Contains(up2, "no saved plan") {
		t.Errorf("update with a saved plan:\n%s", up2)
	}
	s.noLeftovers()

	// 7. uninstall keeps the data; --purge removes it
	un := s.mustRun("uninstall", "agent")
	if exists(filepath.Join(s.bin, "fleet-agent")) || exists(filepath.Join(s.units, "fleet-agent.service")) {
		t.Error("uninstall left the program or its service")
	}
	if !exists(filepath.Join(s.agentData, "hub.json")) || !exists(filepath.Join(s.agentData, "plan.json")) || !strings.Contains(un, "Kept your data") || !strings.Contains(un, "plan.json") {
		t.Errorf("uninstall without --purge must keep the data:\n%s", un)
	}
	s.mustRun("uninstall", "agent", "--purge")
	if exists(s.agentData) {
		t.Error("--purge left the agent's data")
	}
	s.mustRun("uninstall", "hub", "--purge")
	for _, p := range []string{filepath.Join(s.bin, "fleet-hub"), filepath.Join(s.libexec, "fleet-hub"), s.hubData, filepath.Join(s.units, "fleet-hub.service")} {
		if exists(p) {
			t.Errorf("uninstall hub --purge left %s", p)
		}
	}
	if s.countCalls("disable --now fleet-hub.service") == 0 {
		t.Error("uninstall did not stop the hub service")
	}
	if s.realUser {
		// --purge removes the user only when it is the one the installer makes
		// (fleet-hub); a user someone named with FLEET_HUB_USER is theirs
		if _, err := user.Lookup(s.userName); err != nil {
			t.Errorf("--purge deleted %s, a user that is not the installer's own fleet-hub: %v", s.userName, err)
		}
	}
}

// The wrapper that stands in for fleet-hub runs its commands as the hub's user
// and refuses to pretend otherwise for anyone else.
func TestHubCommandWrapper(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	s.mustRun("hub")
	wrapper := filepath.Join(s.bin, "fleet-hub")
	run := func(args ...string) (string, error) {
		cmd := exec.Command(wrapper, args...)
		cmd.Env = dedupe(s.env())
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	if out, err := run("version"); err != nil || strings.TrimSpace(out) != "fleet-hub v9.9.9" {
		t.Errorf("version through the wrapper: %q %v", out, err)
	}
	if os.Geteuid() != 0 {
		out, err := run("fingerprint")
		if err == nil || !strings.Contains(out, "run this with sudo") {
			t.Errorf("a non-root user should be told to use sudo: %q %v", out, err)
		}
		return
	}
	if out, err := run("fingerprint"); err != nil || !regexp.MustCompile(`^[0-9a-f]{64}\n$`).MatchString(out) {
		t.Errorf("fingerprint through the wrapper: %q %v", out, err)
	}
	// settings in the hub's settings file reach its commands
	if err := os.WriteFile(filepath.Join(s.conf, "hub.env"), []byte("# comment\nFLEET_HUB_ADVERTISE=\"hub.lan\"\nFLEET_HUB_ADDR=0.0.0.0:9777\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.setEnv("FLEET_HUB_ADDR=")
	s.setEnv("FLEET_HUB_ADVERTISE=")
	if out, err := run("url"); err != nil || strings.TrimSpace(out) != "https://hub.lan:9777" {
		t.Errorf("url with settings from hub.env: %q %v", out, err)
	}
	// a password reset through the wrapper works on the real data
	out, err := run("reset-password")
	if err != nil || !strings.Contains(out, "Setup code:") {
		t.Errorf("reset-password through the wrapper: %q %v", out, err)
	}
}

// ---- refusing to install a download that does not check out ------------------

func TestTamperedDownloadIsRefused(t *testing.T) {
	needBuild(t)
	rel := release(t, "v9.9.9")
	for _, prog := range []string{"agent", "hub"} {
		t.Run(prog, func(t *testing.T) {
			dir := copyRelease(t, rel)
			name := "fleet-" + prog + "-linux-" + assetArch()
			orig := readFile(t, filepath.Join(rel, name))
			os.Remove(filepath.Join(dir, name))
			// same size, one byte different
			evil := []byte(orig)
			evil[len(evil)/2] ^= 0xff
			if err := os.WriteFile(filepath.Join(dir, name), evil, 0o755); err != nil {
				t.Fatal(err)
			}
			s := newSandbox(t, dir)
			out := s.mustFail("does not match its checksum", prog)
			if !strings.Contains(out, "Nothing was installed") {
				t.Errorf("should say nothing was installed:\n%s", out)
			}
			s.nothingInstalled()
			if len(s.calls()) > 1 || s.calls()[0] != "" {
				t.Errorf("a refused download still touched the service manager: %v", s.calls())
			}
		})
	}
}

func TestBadChecksumFiles(t *testing.T) {
	needBuild(t)
	rel := release(t, "v9.9.9")
	good := readFile(t, filepath.Join(rel, "SHA256SUMS"))
	agentName := "fleet-agent-linux-" + assetArch()
	var agentHash string
	for _, l := range strings.Split(good, "\n") {
		if strings.HasSuffix(l, agentName) {
			agentHash = strings.Fields(l)[0]
		}
	}
	cases := []struct {
		name, sums, want string
	}{
		{"entry missing", strings.ReplaceAll(good, agentName, "other"), "no single checksum"},
		{"entry twice", good + agentHash + "  " + agentName + "\n", "no single checksum"},
		{"empty file", "", "no single checksum"},
		{"short hash", "abc123  " + agentName + "\n", "malformed checksum"},
		{"not hex", strings.Repeat("g", 64) + "  " + agentName + "\n", "no single checksum"},
		{"wrong hash", strings.Repeat("0", 64) + "  " + agentName + "\n", "does not match its checksum"},
		{"hash for a different name", agentHash + "  " + agentName + ".exe\n", "no single checksum"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := copyRelease(t, rel)
			os.Remove(filepath.Join(dir, "SHA256SUMS"))
			if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(c.sums), 0o644); err != nil {
				t.Fatal(err)
			}
			s := newSandbox(t, dir)
			s.mustFail(c.want, "agent")
			s.nothingInstalled()
		})
	}
	// forms that sha256sum itself writes are accepted
	for name, line := range map[string]string{
		"upper case":  strings.ToUpper(agentHash) + "  " + agentName + "\n",
		"binary mode": agentHash + " *" + agentName + "\n",
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			dir := copyRelease(t, rel)
			os.Remove(filepath.Join(dir, "SHA256SUMS"))
			if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(line), 0o644); err != nil {
				t.Fatal(err)
			}
			s := newSandbox(t, dir)
			s.setEnv("FLEET_SYSTEMD=no")
			s.mustRun("agent")
		})
	}
}

func TestMissingDownloadsAreExplained(t *testing.T) {
	needLinux(t)
	s := newSandbox(t, "/nonexistent-release-folder")
	out := s.mustFail("could not download", "agent")
	if !strings.Contains(out, "internet connection") {
		t.Errorf("no hint about what to check:\n%s", out)
	}
	s.nothingInstalled()
}

// A program that downloads fine but cannot run here must not be installed.
func TestProgramThatDoesNotRunIsRefused(t *testing.T) {
	needLinux(t)
	dir, err := os.MkdirTemp(workDir, "broken")
	if err != nil {
		t.Fatal(err)
	}
	name := "fleet-agent-linux-" + assetArch()
	body := []byte("#!/bin/sh\necho 'cannot execute: exec format error'; exit 126\n")
	os.WriteFile(filepath.Join(dir, name), body, 0o755)
	sum := sha256.Sum256(body)
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0o644)
	s := newSandbox(t, dir)
	s.mustFail("does not run on this computer", "agent")
	s.nothingInstalled()
}

// ---- hostile or mistyped input ------------------------------------------------

func TestInputsAreChecked(t *testing.T) {
	needLinux(t)
	canary := filepath.Join(os.TempDir(), "fleet-installer-canary-"+strconv.Itoa(os.Getpid()))
	os.Remove(canary)
	t.Cleanup(func() { os.Remove(canary) })
	inj := ";touch " + canary
	cases := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"join code not ours", nil, []string{"agent", "--join", "hello"}, "not a join code"},
		{"join code with shell characters", nil, []string{"agent", "--join", "FM1.abc" + inj}, "characters a join code never has"},
		{"join code with substitution", nil, []string{"agent", "--join", "FM1.$(touch " + canary + ")"}, "characters a join code never has"},
		{"join needs a value", nil, []string{"agent", "--join"}, "needs the code"},
		{"join on the hub", nil, []string{"hub", "--join", "FM1.abc"}, "not the hub"},
		{"version with shell characters", nil, []string{"agent", "--version", "v1.2.3" + inj}, "release name"},
		{"version with path parts", nil, []string{"agent", "--version", "../../x"}, "release name"},
		{"version without v", nil, []string{"agent", "--version", "1.2.3"}, "release name"},
		{"version with four parts", nil, []string{"agent", "--version", "v1.2.3.4"}, "release name"},
		{"version with a suffix but no dash", nil, []string{"agent", "--version", "v1.2.3rc1"}, "release name"},
		{"version with an empty suffix", nil, []string{"agent", "--version", "v1.2.3-"}, "release name"},
		{"version with a newline", nil, []string{"agent", "--version", "v1.2.3\nv1.2.3"}, "release name"},
		{"unknown option", nil, []string{"agent", "--frobnicate"}, "unknown option"},
		{"unknown command", nil, []string{"explode"}, "unknown command"},
		{"uninstall of nothing", nil, []string{"uninstall"}, "uninstall what"},
		{"uninstall of something else", nil, []string{"uninstall", "everything"}, "hub or agent"},
		{"uninstall option", nil, []string{"uninstall", "hub", "--all"}, "unknown option"},
		{"bin folder with a space", []string{"FLEET_BIN_DIR=/usr/local/my bin"}, []string{"agent"}, "FLEET_BIN_DIR"},
		{"bin folder with shell characters", []string{"FLEET_BIN_DIR=/x" + inj}, []string{"agent"}, "FLEET_BIN_DIR"},
		{"bin folder with a quote", []string{"FLEET_BIN_DIR=/x\"y"}, []string{"agent"}, "FLEET_BIN_DIR"},
		{"bin folder that is relative", []string{"FLEET_BIN_DIR=bin"}, []string{"agent"}, "full path"},
		{"bin folder with dot dot", []string{"FLEET_BIN_DIR=/usr/../etc"}, []string{"agent"}, "FLEET_BIN_DIR"},
		{"unit folder with a newline", []string{"FLEET_UNIT_DIR=/x\nExecStart=/bin/sh"}, []string{"agent"}, "FLEET_UNIT_DIR"},
		{"data folder with a percent", []string{"FLEET_AGENT_DATA=/x/%h"}, []string{"agent"}, "FLEET_AGENT_DATA"},
		{"hub data with a dollar", []string{"FLEET_HUB_DATA=/x/$HOME"}, []string{"hub"}, "FLEET_HUB_DATA"},
		{"hub user with shell characters", []string{"FLEET_HUB_USER=root" + inj}, []string{"hub"}, "FLEET_HUB_USER"},
		{"hub user that is upper case", []string{"FLEET_HUB_USER=Root"}, []string{"hub"}, "FLEET_HUB_USER"},
		{"download over plain http", []string{"FLEET_BASE_URL=http://example.com/r"}, []string{"agent"}, "must start with https://"},
		{"download over ftp", []string{"FLEET_BASE_URL=ftp://example.com/r"}, []string{"agent"}, "must start with https://"},
		{"download address with a space", []string{"FLEET_BASE_URL=https://example.com/a b"}, []string{"agent"}, "not allowed"},
		{"download address with substitution", []string{"FLEET_BASE_URL=https://example.com/$(id)"}, []string{"agent"}, "not allowed"},
		{"download address with a query", []string{"FLEET_BASE_URL=https://example.com/a?b=c"}, []string{"agent"}, "not allowed"},
		{"systemd setting", []string{"FLEET_SYSTEMD=maybe"}, []string{"agent"}, "yes or no"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newSandbox(t, "/nonexistent-release-folder")
			for _, e := range c.env {
				s.setEnv(e)
			}
			out := s.mustFail(c.want, c.args...)
			if exists(canary) {
				t.Fatalf("input was run as a command:\n%s", out)
			}
			s.nothingInstalled()
		})
	}
}

func TestNeedsRoot(t *testing.T) {
	needLinux(t)
	if os.Geteuid() == 0 {
		t.Skip("running as root; the check cannot fail")
	}
	s := newSandbox(t, "/nonexistent-release-folder")
	s.setEnv("FLEET_NO_ROOT_CHECK=")
	s.mustFail("administrator rights", "agent")
	s.mustFail("administrator rights", "hub")
	s.mustFail("administrator rights", "uninstall", "agent")
	s.nothingInstalled()
}

// ---- the options ---------------------------------------------------------------

func TestNoServiceInstallsOnlyTheProgram(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	out := s.mustRun("agent", "--no-service")
	if !strings.Contains(out, "Start the agent with") {
		t.Errorf("no instructions to start it:\n%s", out)
	}
	if exists(s.units) || exists(s.conf) {
		t.Error("--no-service wrote service files")
	}
	if n := len(s.calls()); n > 1 || s.calls()[0] != "" {
		t.Errorf("--no-service used the service manager: %v", s.calls())
	}
	if !exists(filepath.Join(s.bin, "fleet-agent")) {
		t.Error("program missing")
	}
	s.noLeftovers()
}

func TestWithoutSystemd(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	s.setEnv("FLEET_SYSTEMD=no")
	out := s.mustRun("hub")
	if !strings.Contains(out, "does not use systemd") && !strings.Contains(out, "nothing starts it for you") {
		t.Errorf("should say nothing will start the hub:\n%s", out)
	}
	if !strings.Contains(out, "prints a setup code the first time it starts") {
		t.Errorf("a hub that never ran has no code to show:\n%s", out)
	}
	if exists(s.units) {
		t.Error("wrote unit files without systemd")
	}
}

func TestJoinCodeFromTheEnvironmentIsChecked(t *testing.T) {
	needLinux(t)
	s := newSandbox(t, "/nonexistent-release-folder")
	s.setEnv("FLEET_JOIN_CODE=nonsense")
	s.mustFail("not a join code", "agent")
	// the hub ignores it
	s.mustFail("could not download", "hub")
}

// A failed join still leaves a working agent, but says loudly that the rig is
// not paired, and exits with an error so scripts notice.
func TestFailedJoinIsReported(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	// a well-formed code for a hub that is not there
	code := "FM1.eyJ2IjoxLCJodWIiOiJodHRwczovLzEyNy4wLjAuMToxIiwiZnAiOiIwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwIiwidG9rZW4iOiJhYmMifQ"
	out := s.mustFail("NOT paired yet", "agent", "--join", code)
	if !strings.Contains(out, "Fix the problem above") {
		t.Errorf("no next step:\n%s", out)
	}
	if !exists(filepath.Join(s.bin, "fleet-agent")) {
		t.Error("the agent should still be installed")
	}
	if exists(filepath.Join(s.agentData, "hub.json")) {
		t.Error("a pairing was saved for a join that failed")
	}
}

// ---- uninstall safety ------------------------------------------------------------

func TestPurgeOnlyDeletesFoldersThatAreClearlyOurs(t *testing.T) {
	needLinux(t)
	s := newSandbox(t, "/nonexistent-release-folder")
	s.setEnv("FLEET_SYSTEMD=no")

	// wrong name: left alone
	other := filepath.Join(s.root, "var/lib/precious")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, "agent.token"), []byte("x"), 0o600)
	s.setEnv("FLEET_AGENT_DATA=" + other)
	out := s.mustRun("uninstall", "agent", "--purge")
	if !exists(other) || !strings.Contains(out, "Not deleting") {
		t.Errorf("purged a folder with another name:\n%s", out)
	}

	// right name, but nothing of ours inside: left alone
	s.setEnv("FLEET_AGENT_DATA=" + s.agentData)
	os.MkdirAll(s.agentData, 0o755)
	os.WriteFile(filepath.Join(s.agentData, "photos.zip"), []byte("x"), 0o600)
	out = s.mustRun("uninstall", "agent", "--purge")
	if !exists(filepath.Join(s.agentData, "photos.zip")) || !strings.Contains(out, "does not look like") {
		t.Errorf("purged a folder that is not ours:\n%s", out)
	}

	// right name, ours: deleted
	os.WriteFile(filepath.Join(s.agentData, "agent.token"), []byte("x"), 0o600)
	out = s.mustRun("uninstall", "agent", "--purge")
	if exists(s.agentData) {
		t.Errorf("did not purge our own folder:\n%s", out)
	}

	// a folder the check would otherwise accept, but reached through a path
	// with dot-dot, is refused before anything is touched
	s.setEnv("FLEET_AGENT_DATA=" + s.root + "/var/lib/../lib/fleet-agent")
	s.mustFail("FLEET_AGENT_DATA", "uninstall", "agent", "--purge")
}

// ---- a download cut short must not install anything -------------------------------

func TestCutShortScriptDoesNothing(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	lines := strings.Split(string(scriptSrc), "\n")
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) < 100 {
		t.Fatal("script is shorter than expected")
	}
	if !strings.HasPrefix(lines[len(lines)-1], "_fleet_installer ") {
		t.Fatalf("the script must end by starting itself, so a cut-short copy cannot run; last line: %q", lines[len(lines)-1])
	}
	open, closing := -1, -1
	for i, l := range lines {
		if l == "_fleet_installer() {" {
			open = i
		}
		if l == "}" {
			closing = i
		}
	}
	if open < 0 || closing < open {
		t.Fatal("the whole body must be inside one function, _fleet_installer")
	}

	// The shell runs each complete command as it reads it, so a copy cut off
	// anywhere either stops at an unfinished function or runs only the plain
	// lines before it. The one thing that could still run is a cut in the first
	// word of a line, which the shell takes for a whole command. So: no prefix of
	// the first word of any top-level line may be the name of a real program
	// (that is how a script that starts with "make_dir() {" ran make).
	word := regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(\s|\(|$)`)
	var topLevel []int
	for i := range lines {
		if i <= open || i >= closing {
			topLevel = append(topLevel, i)
		}
	}
	nwords := 0
	for _, i := range topLevel {
		m := word.FindStringSubmatch(lines[i])
		if m == nil {
			continue // a comment, a blank line, or an assignment (NAME=...)
		}
		for n := 1; n <= len(m[1]); n++ {
			prefix := m[1][:n]
			nwords++
			if n == len(m[1]) && (prefix == "set" || prefix == "umask") {
				continue // shell built-ins: the shell never looks them up as programs
			}
			if path, err := exec.LookPath(prefix); err == nil {
				t.Errorf("a download cut inside the first word of line %d (%q) would run %s", i+1, lines[i], path)
			}
		}
	}
	if nwords < 10 {
		t.Fatalf("expected more first words among the top-level lines, found %d", nwords)
	}

	// With nothing to run, cut the script at every byte: no copy may leave
	// anything behind.
	trip := filepath.Join(s.root, "empty-path")
	if err := os.MkdirAll(trip, 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(dedupe(s.env()), "PATH="+trip) // no program can be found at all
	run := func(shell string, cut int) string {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "-s", "--", "hub")
		cmd.Env = env
		cmd.Stdin = bytes.NewReader(scriptSrc[:cut])
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.WaitDelay = 5 * time.Second
		_ = cmd.Run()
		if exists(s.libexec) || exists(s.units) || exists(s.hubData) {
			return "installed something\n" + out.String()
		}
		return ""
	}

	// the byte offsets that start a top-level line, and everything inside one
	offsets := make([]int, len(lines)+1)
	for i, l := range lines {
		offsets[i+1] = offsets[i] + len(l) + 1
	}
	inTopLine := map[int]bool{}
	for _, i := range topLevel {
		for b := offsets[i]; b < offsets[i+1] && b < len(scriptSrc); b++ {
			inTopLine[b] = true
		}
	}
	for _, shell := range []string{"sh", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			t.Logf("no %s here; skipped", shell)
			continue
		}
		step := 1
		if shell != "sh" {
			step = 9 // every byte under sh; the other shell reads the same text, so sample it
		}
		var cuts []int
		// (the last byte is only the final newline: without it the script is whole)
		for cut := 1; cut < len(scriptSrc)-1; cut++ {
			if step == 1 || inTopLine[cut] || cut%step == 0 {
				cuts = append(cuts, cut)
			}
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		var bad []string
		next := make(chan int)
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for cut := range next {
					if msg := run(path, cut); msg != "" {
						mu.Lock()
						bad = append(bad, fmt.Sprintf("under %s, a script cut at byte %d (of %d) did something: %s...%s", shell, cut, len(scriptSrc), msg, tail(scriptSrc[:cut], 120)))
						mu.Unlock()
					}
				}
			}()
		}
		for _, cut := range cuts {
			next <- cut
		}
		close(next)
		wg.Wait()
		if len(bad) > 0 {
			sort.Strings(bad)
			if len(bad) > 3 {
				bad = bad[:3]
			}
			t.Fatalf("%s", strings.Join(bad, "\n"))
		}
		t.Logf("%s: %d cuts, none did anything", shell, len(cuts))
	}
	// the whole thing does install
	s.setEnv("FLEET_SYSTEMD=no")
	s.mustRun("hub")
}

func tail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

// ---- other shells -----------------------------------------------------------------

func TestWorksInOtherShells(t *testing.T) {
	needBuild(t)
	rel := release(t, "v9.9.9")
	for _, shell := range []string{"dash", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			s := newSandbox(t, rel)
			s.setEnv("FLEET_SYSTEMD=no")
			if out, err := s.runShell(path, scriptSrc, "agent"); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !exists(filepath.Join(s.bin, "fleet-agent")) {
				t.Error("not installed")
			}
		})
	}
}

func TestHelpAndVersionNeedNothing(t *testing.T) {
	needLinux(t)
	s := newSandbox(t, "/nonexistent-release-folder")
	out := s.mustRun("help")
	for _, want := range []string{"install.sh hub", "install.sh agent", "--join CODE", "--purge"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
	if out := s.mustRun("version"); !strings.Contains(out, "not from a release") {
		t.Errorf("an unstamped script should say so: %q", out)
	}
	stamped := bytes.Replace(scriptSrc, []byte("VERSION='@@VERSION@@'"), []byte("VERSION='v1.2.3'"), 1)
	if bytes.Equal(stamped, scriptSrc) {
		t.Fatal("the version placeholder is not where the release workflow expects it")
	}
	if out, err := s.runShell("sh", stamped, "version"); err != nil || strings.TrimSpace(out) != "install.sh v1.2.3" {
		t.Errorf("stamped version: %q %v", out, err)
	}
}

// A stamped script downloads the release it was stamped with, so the script and
// the programs always belong together.
func TestStampedScriptUsesItsOwnRelease(t *testing.T) {
	needLinux(t)
	stamped := bytes.Replace(scriptSrc, []byte("VERSION='@@VERSION@@'"), []byte("VERSION='v1.2.3'"), 1)
	s := newSandbox(t, "/unused")
	s.setEnv("FLEET_BASE_URL=")
	// the address that would be used is shown in the failure; curl is pointed
	// at a name that cannot resolve so no real network is needed
	fake := filepath.Join(s.fakeBin, "curl")
	os.WriteFile(fake, []byte("#!/bin/sh\nfor a; do last=$a; done\necho \"would fetch $last\" >&2\nexit 22\n"), 0o755)
	out, err := s.runShell("sh", stamped, "agent")
	if err == nil || !strings.Contains(out, "https://github.com/kkevarms/fleet-manager/releases/download/v1.2.3/SHA256SUMS") {
		t.Errorf("stamped script should fetch its own release:\n%s", out)
	}
	out, err = s.runShell("sh", stamped, "agent", "--version", "v2.0.0")
	if err == nil || !strings.Contains(out, "/releases/download/v2.0.0/SHA256SUMS") {
		t.Errorf("--version should win:\n%s", out)
	}
	out, err = s.runShell("sh", scriptSrc, "agent")
	if err == nil || !strings.Contains(out, "/releases/latest/download/SHA256SUMS") {
		t.Errorf("an unstamped script should use the newest release:\n%s", out)
	}
	if exists(s.bin + "/fleet-agent") {
		t.Error("installed something from a download that failed")
	}
}

// ---- the Windows installer ------------------------------------------------------------

func pwshPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("PWSH"); p != "" {
		return p
	}
	p, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("PowerShell 7 (pwsh) is not installed, so install.ps1 is not tested here")
	}
	return p
}

// windowsRelease lays out a release folder the way the Windows installer wants
// it: the same programs, named for Windows. (They are Linux builds, so the test
// can run them; only the names matter to the installer.)
func windowsRelease(t *testing.T, version string) string {
	t.Helper()
	src := release(t, version)
	dir := filepath.Join(workDir, "winrelease-"+version)
	releasesMu.Lock()
	defer releasesMu.Unlock()
	if _, err := os.Stat(dir); err == nil {
		return dir
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sums strings.Builder
	for _, prog := range []string{"agent", "hub"} {
		data, err := os.ReadFile(filepath.Join(src, "fleet-"+prog+"-linux-"+assetArch()))
		if err != nil {
			t.Fatal(err)
		}
		name := "fleet-" + prog + "-windows-amd64.exe"
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWindowsInstallerLogic(t *testing.T) {
	needBuild(t)
	pwsh := pwshPath(t)
	rel1 := windowsRelease(t, "v9.9.9")
	rel2 := windowsRelease(t, "v9.9.10")
	root, err := os.MkdirTemp("", "fleetwin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-File", filepath.Join(scriptDir, "windows_harness.ps1"),
		"-Script", filepath.Join(scriptDir, "install.ps1"), "-Release", rel1, "-Release2", rel2, "-Root", root,
		"-HubPort", strconv.Itoa(freePort(t)), "-AgentPort", strconv.Itoa(freePort(t)))
	cmd.Env = append(os.Environ(), "DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1", "DOTNET_CLI_TELEMETRY_OPTOUT=1", "POWERSHELL_TELEMETRY_OPTOUT=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second
	err = cmd.Run()
	pass, fail := 0, 0
	for _, line := range strings.Split(out.String(), "\n") {
		switch {
		case strings.HasPrefix(line, "PASS "):
			pass++
		case strings.HasPrefix(line, "FAIL "):
			fail++
			t.Errorf("%s", line)
		}
	}
	if err != nil || fail > 0 || pass < 50 {
		t.Fatalf("harness: %v (%d passed, %d failed)\n%s", err, pass, fail, out.String())
	}
	t.Logf("%d checks passed", pass)
}

// ---- the release build ---------------------------------------------------------------

// The release script's folder is what the installers download from, so the
// script, the checksums and the programs must agree. This builds one for real
// and installs from it.
func TestReleaseBuildFeedsTheInstaller(t *testing.T) {
	needBuild(t)
	out := filepath.Join(workDir, "dist-v7.7.7")
	build := func(version, dir string) ([]byte, error) {
		cmd := exec.Command("sh", filepath.Join(scriptDir, "build-release.sh"), version, dir)
		cmd.Env = append(os.Environ(), "TARGETS=linux/"+assetArch()+" windows/amd64")
		return cmd.CombinedOutput()
	}
	if b, err := build("v7.7.7", out); err != nil {
		t.Fatalf("build-release.sh: %v\n%s", err, b)
	}
	for _, f := range []string{
		"fleet-agent-linux-" + assetArch(), "fleet-hub-linux-" + assetArch(), "fleet-agent-windows-amd64.exe", "fleet-hub-windows-amd64.exe",
		"install.sh", "install.ps1", "SHA256SUMS",
	} {
		if !exists(filepath.Join(out, f)) {
			t.Errorf("release lacks %s", f)
		}
	}
	// every file is in SHA256SUMS and checks out
	check := exec.Command("sha256sum", "-c", "SHA256SUMS")
	check.Dir = out
	if b, err := check.CombinedOutput(); err != nil {
		t.Errorf("sha256sum -c: %v\n%s", err, b)
	}
	sums := readFile(t, filepath.Join(out, "SHA256SUMS"))
	for _, f := range []string{"install.sh", "install.ps1", "fleet-agent-windows-amd64.exe"} {
		if !strings.Contains(sums, "  "+f+"\n") {
			t.Errorf("SHA256SUMS does not list %s", f)
		}
	}
	// the installers are stamped, once, with the same version as the programs
	for f, want := range map[string]string{"install.sh": "VERSION='v7.7.7'", "install.ps1": "$script:FleetStampedVersion = 'v7.7.7'"} {
		body := readFile(t, filepath.Join(out, f))
		if strings.Contains(body, "@@VERSION@@") || strings.Count(body, want) != 1 {
			t.Errorf("%s is not stamped exactly once with %s", f, want)
		}
	}
	if got := mode(t, filepath.Join(out, "install.sh")); got&0o111 == 0 {
		t.Errorf("install.sh is not executable: %v", got)
	}

	// and the stamped installer installs that release
	stamped, err := os.ReadFile(filepath.Join(out, "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := newSandbox(t, out)
	s.setEnv("FLEET_BASE_URL=file://" + out) // a local folder instead of GitHub
	if o, err := s.runShell("sh", stamped, "agent", "--no-service"); err != nil || !strings.Contains(o, "Installing fleet-agent v7.7.7") {
		t.Fatalf("install from the built release: %v\n%s", err, o)
	}
	if v, err := exec.Command(filepath.Join(s.bin, "fleet-agent"), "version").Output(); err != nil || strings.TrimSpace(string(v)) != "fleet-agent v7.7.7" {
		t.Errorf("installed program version: %q %v", v, err)
	}

	// it will not mix with an earlier build, and refuses names that are not releases
	if b, err := build("v7.7.8", out); err == nil || !strings.Contains(string(b), "not empty") {
		t.Errorf("a second build into the same folder should be refused: %v\n%s", err, b)
	}
	for _, bad := range []string{"1.2.3", "v1.2", "v1.2.3;id", "v1.2.3/../x", "latest", ""} {
		if b, err := build(bad, filepath.Join(workDir, "dist-bad")); err == nil {
			t.Errorf("version %q was accepted:\n%s", bad, b)
		}
	}
	if exists(filepath.Join(workDir, "dist-bad")) && len(mustReadDir(t, filepath.Join(workDir, "dist-bad"))) > 0 {
		t.Error("a refused build left files behind")
	}
}

func mustReadDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// processUID is the user a running program belongs to, from its pid file.
func processUID(t *testing.T, pidFile string) int {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	status, err := os.ReadFile("/proc/" + strings.TrimSpace(string(b)) + "/status")
	if err != nil {
		t.Fatalf("the service is not running: %v", err)
	}
	m := regexp.MustCompile(`(?m)^Uid:\s+(\d+)`).FindStringSubmatch(string(status))
	if m == nil {
		t.Fatalf("no Uid in %s", status)
	}
	uid, _ := strconv.Atoi(m[1])
	return uid
}
