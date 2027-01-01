package main

import (
	"bufio"
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the tests start the real agent: the test binary re-runs itself
// as the agent when FLEET_AGENT_AS_MAIN is set, and as a program that only runs
// (see standInProgram) when FLEET_TEST_STAND_IN is.
func TestMain(m *testing.M) {
	if os.Getenv("FLEET_AGENT_AS_MAIN") == "1" {
		main()
		return
	}
	if os.Getenv(standInVar) == "1" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestDefaultListenAddressIsThisMachineOnly(t *testing.T) {
	if !isLoopbackAddr(defaultAddr) {
		t.Fatalf("defaultAddr %q is reachable from other computers", defaultAddr)
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:9400": true, "127.1.2.3:1": true, "[::1]:9400": true, "localhost:9400": true,
		"[::ffff:127.0.0.1]:9400": true,
		":9400":                   false, "0.0.0.0:9400": false, "[::]:9400": false,
		"192.168.1.5:9400": false, "example.com:9400": false, "9400": false, "": false,
	} {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestSignInHost(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:9400":   "127.0.0.1:9400",
		"[::]:9400":        "<this-machine>:9400",
		"0.0.0.0:9400":     "<this-machine>:9400",
		"192.168.1.5:9400": "192.168.1.5:9400",
	} {
		if got := signInHost(addr); got != want {
			t.Errorf("signInHost(%q) = %q, want %q", addr, got, want)
		}
	}
}

func TestTokenCommandNeverInventsATokenInTheWrongFolder(t *testing.T) {
	skipOnWindows(t)
	root := filepath.Join(privateTempDir(t), "fresh")
	t.Setenv("FLEET_AGENT_DATA", root)
	var out, errOut bytes.Buffer

	for _, args := range [][]string{{"token"}, {"token", "rotate"}} {
		out.Reset()
		errOut.Reset()
		err := run(args, &out, &errOut)
		if err == nil {
			t.Fatalf("%v with no token file succeeded and printed %q", args, out.String())
		}
		if !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "FLEET_AGENT_DATA") {
			t.Errorf("%v: the error should name the folder it looked in and how to change it: %v", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%v printed %q on stdout", args, out.String())
		}
	}
	if _, err := os.Stat(root); err == nil {
		t.Error("`token` created a data folder as a side effect")
	}
}

func TestTokenCommandPrintsAndRotates(t *testing.T) {
	skipOnWindows(t)
	root := privateTempDir(t)
	t.Setenv("FLEET_AGENT_DATA", root)
	layout := newLayout(root)
	old, _, err := ensureToken(layout.TokenFile)
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := run([]string{"token"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != old {
		t.Errorf("printed %q, want the existing token", out.String())
	}
	if !strings.Contains(errOut.String(), layout.TokenFile) {
		t.Errorf("stderr should say which file the token came from: %q", errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if err := run([]string{"token", "rotate"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	fresh := strings.TrimSpace(out.String())
	if fresh == "" || fresh == old {
		t.Errorf("rotate printed %q (old %q)", fresh, old)
	}
	if got, _ := readToken(layout.TokenFile); got != fresh {
		t.Error("the printed token is not the one in the file")
	}
	if !strings.Contains(errOut.String(), layout.TokenFile) {
		t.Errorf("stderr should name the file that was replaced: %q", errOut.String())
	}

	for _, bad := range [][]string{{"token", "frobnicate"}, {"token", "rotate", "now"}, {"bogus"}} {
		if err := run(bad, &out, &errOut); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	out.Reset()
	if err := run([]string{"help"}, &out, &errOut); err != nil || !strings.Contains(out.String(), "fleet-agent token") {
		t.Errorf("help: %v %q", err, out.String())
	}
}

type runningAgent struct {
	cmd  *exec.Cmd
	addr string
	log  *syncBuffer
	done chan error
}

// syncBuffer is a log the test reads while the agent's output is still arriving.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) WriteString(str string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.WriteString(str)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitForLog waits until the agent has printed something containing want.
func (a *runningAgent) waitForLog(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(a.log.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("the agent never printed %q:\n%s", want, a.log.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startAgent runs the real agent as a separate process on a free port.
func startAgent(t *testing.T, listen string) *runningAgent {
	t.Helper()
	return startAgentIn(t, listen, privateTempDir(t))
}

// startAgentIn is startAgent with a data folder of the caller's choosing, so a
// test can start the agent again on the same folder.
func startAgentIn(t *testing.T, listen, dataDir string) *runningAgent {
	t.Helper()
	skipOnWindows(t)
	cmd := exec.Command(os.Args[0], "run")
	cmd.Env = append(os.Environ(),
		"FLEET_AGENT_AS_MAIN=1",
		"FLEET_AGENT_ADDR="+listen,
		"FLEET_AGENT_DATA="+dataDir,
	)
	pipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	a := &runningAgent{cmd: cmd, log: &syncBuffer{}, done: make(chan error, 1)}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			<-a.done
		}
	})

	addrRe := regexp.MustCompile(`listening on http://(\S+)`)
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pipe)
		sent := false
		for sc.Scan() {
			line := sc.Text()
			a.log.WriteString(line + "\n")
			if m := addrRe.FindStringSubmatch(line); m != nil && !sent {
				found <- m[1]
				sent = true
			}
		}
		a.done <- cmd.Wait()
	}()
	select {
	case a.addr = <-found:
	case <-time.After(10 * time.Second):
		t.Fatalf("the agent never said it was listening:\n%s", a.log.String())
	}
	return a
}

func (a *runningAgent) stop(t *testing.T) error {
	t.Helper()
	a.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-a.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the agent ignored SIGTERM")
		return nil
	}
}

func TestRealAgentOnLoopbackIsQuietAndShutsDownCleanly(t *testing.T) {
	a := startAgent(t, "127.0.0.1:0")
	if !strings.HasPrefix(a.addr, "127.0.0.1:") {
		t.Fatalf("listening on %q", a.addr)
	}
	resp, err := http.Get("http://" + a.addr + "/profiles")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /profiles without a token: %d, want 401", resp.StatusCode)
	}
	if err := a.stop(t); err != nil {
		t.Errorf("SIGTERM should be a clean exit, got %v\n%s", err, a.log.String())
	}
	if strings.Contains(a.log.String(), "WARNING") {
		t.Errorf("a loopback-only agent should not warn:\n%s", a.log.String())
	}
}

func TestRealAgentWarnsWhenListeningBeyondThisMachine(t *testing.T) {
	a := startAgent(t, "0.0.0.0:0")
	a.waitForLog(t, "WARNING: listening beyond this machine") // it is printed just after "listening on"
	a.stop(t)
	if !strings.Contains(a.log.String(), "WARNING: listening beyond this machine over plain HTTP") {
		t.Errorf("no warning for a wide bind:\n%s", a.log.String())
	}
	if strings.Contains(a.log.String(), "agent.token") && strings.Contains(a.log.String(), "Bearer") {
		t.Errorf("log looks like it contains credentials:\n%s", a.log.String())
	}
}

func TestRealAgentRefusesAnOpenDataFolder(t *testing.T) {
	skipOnWindows(t)
	bad := privateTempDir(t)
	if err := os.Chmod(bad, 0o777); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "run")
	cmd.Env = append(os.Environ(), "FLEET_AGENT_AS_MAIN=1", "FLEET_AGENT_ADDR=127.0.0.1:0", "FLEET_AGENT_DATA="+bad)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "writable by other users") {
		t.Errorf("the agent started on a world-writable data folder: %v\n%s", err, out)
	}
}

func TestVersionCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"version"}, &out, &errOut); err != nil || out.String() != "fleet-agent "+Version+"\n" {
		t.Fatalf("version: %q, %v", out.String(), err)
	}
	if err := run([]string{"version", "extra"}, &out, &errOut); err == nil {
		t.Fatal("version took an argument")
	}
}
