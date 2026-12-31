//go:build !windows

package install

// Tests added after an adversarial review of the installer. Each one is a
// thing the review found that no test had noticed.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeProgramRelease makes a release folder whose agent is the given script.
func fakeProgramRelease(t *testing.T, script string) string {
	t.Helper()
	dir, err := os.MkdirTemp(workDir, "fake")
	if err != nil {
		t.Fatal(err)
	}
	name := "fleet-agent-linux-" + assetArch()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(script))
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// pathWithout makes a folder holding a link to every program on this computer
// except the named ones, for a run on a computer that lacks them.
func pathWithout(t *testing.T, missing ...string) string {
	t.Helper()
	dir := t.TempDir()
	skip := map[string]bool{}
	for _, m := range missing {
		skip[m] = true
	}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if skip[e.Name()] {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if _, err := os.Lstat(p); err == nil {
				continue
			}
			if info, err := os.Stat(filepath.Join(d, e.Name())); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				_ = os.Symlink(filepath.Join(d, e.Name()), p)
			}
		}
	}
	return dir
}

func ownerOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Uid)
}

// The service files are compared whole, not by a few phrases: a misspelled
// directive (RestrictAddrFamilies was one) is silently ignored by systemd, and
// a deleted hardening line would pass a spot check.
func TestServiceFilesAreExactlyAsDesigned(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	s.setEnv("FLEET_SYSTEMD=yes")
	s.mustRun("hub")
	s.mustRun("agent")

	wantAgent := fmt.Sprintf(`# Written by the Fleet Manager installer, which puts it back the way it is here
# each time it runs. Put your own settings in %[1]s/agent.env, or use
# "systemctl edit fleet-agent" for anything else.
[Unit]
Description=Fleet Manager agent (mining rig)
Documentation=https://github.com/kkevarms/fleet-manager
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=FLEET_AGENT_DATA=%[2]s
EnvironmentFile=-%[1]s/agent.env
ExecStart=%[3]s/fleet-agent run
Restart=always
RestartSec=5
TimeoutStopSec=20
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
`, s.conf, s.agentData, s.bin)
	wantHub := fmt.Sprintf(`# Written by the Fleet Manager installer, which puts it back the way it is here
# each time it runs. Put your own settings in %[1]s/hub.env, or use
# "systemctl edit fleet-hub" for anything else.
[Unit]
Description=Fleet Manager hub (dashboard)
Documentation=https://github.com/kkevarms/fleet-manager
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=%[2]s
Group=%[2]s
Environment=FLEET_HUB_DATA=%[3]s
EnvironmentFile=-%[1]s/hub.env
ExecStart=%[4]s/fleet-hub run
Restart=always
RestartSec=5
TimeoutStopSec=20
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ReadWritePaths=%[3]s
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
ProtectHostname=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes

[Install]
WantedBy=multi-user.target
`, s.conf, s.userName, s.hubData, s.libexec)
	for name, want := range map[string]string{"fleet-agent.service": wantAgent, "fleet-hub.service": wantHub} {
		if got := readFile(t, filepath.Join(s.units, name)); got != want {
			t.Errorf("%s is not as designed.\n--- got\n%s\n--- want\n%s", name, got, want)
		}
	}

	// and systemd itself, where it can be asked, accepts every directive
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Log("no systemd-analyze here; the directive names were not checked by systemd")
		return
	}
	for _, name := range []string{"fleet-agent.service", "fleet-hub.service"} {
		out, _ := exec.Command("systemd-analyze", "verify", "--man=no", filepath.Join(s.units, name)).CombinedOutput()
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "Unknown key") || strings.Contains(line, "Unknown lvalue") || strings.Contains(line, "Unknown section") {
				t.Errorf("systemd does not know a setting in %s: %s", name, line)
			}
		}
	}
}

// Whatever umask the person's root shell has, the folders the installer makes
// are the usual ones: under 027 or 077 the hub's own user could not reach its
// program, and under 0 a folder anyone can write to would hold what root runs.
func TestStrictUmaskStillGivesTheUsualFolders(t *testing.T) {
	needBuild(t)
	for _, um := range []string{"077", "027", "0"} {
		t.Run("umask "+um, func(t *testing.T) {
			s := newSandbox(t, release(t, "v9.9.9"))
			s.setEnv("FLEET_SYSTEMD=no")
			out, err := s.runShell("sh", append([]byte("umask "+um+"\n"), scriptSrc...), "hub")
			if err != nil {
				t.Fatalf("install under umask %s failed: %v\n%s", um, err, out)
			}
			for _, d := range []string{filepath.Dir(s.libexec), s.libexec, filepath.Dir(s.hubData)} {
				if got := mode(t, d); got != 0o755 {
					t.Errorf("under umask %s, %s has mode %v, want 0755", um, strings.TrimPrefix(d, s.root), got)
				}
			}
			if got := mode(t, s.hubData); got != 0o700 {
				t.Errorf("under umask %s, the hub's data folder has mode %v, want 0700", um, got)
			}
			for _, f := range []string{filepath.Join(s.libexec, "fleet-hub"), filepath.Join(s.bin, "fleet-hub")} {
				if got := mode(t, f); got != 0o755 {
					t.Errorf("under umask %s, %s has mode %v, want 0755", um, strings.TrimPrefix(f, s.root), got)
				}
			}
		})
	}
}

// A folder that is not the hub's must not be taken over just because someone
// pointed FLEET_HUB_DATA at it.
func TestHubDataFolderMustBeEmptyOrAHubs(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	if err := os.MkdirAll(s.hubData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.hubData, "photos.zip"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.mustFail("do not look like a hub's data", "hub")
	if got := mode(t, s.hubData); got != 0o755 {
		t.Errorf("the folder's mode was changed to %v", got)
	}
	if exists(s.libexec) || exists(s.units) {
		t.Error("something was installed before the check")
	}
	// a link in its place is refused too
	link := filepath.Join(s.root, "link-to-data")
	if err := os.Symlink(s.hubData, link); err != nil {
		t.Fatal(err)
	}
	s.setEnv("FLEET_HUB_DATA=" + link)
	s.mustFail("is a link", "hub")
	// and a data folder that ends in a slash is refused before anything is made
	s.setEnv("FLEET_HUB_DATA=" + s.hubData + "/")
	s.mustFail("must not end with /", "hub")
}

// A hub that was once started by hand as root leaves its data owned by root,
// which the hub's own user (the service) could not read.
func TestRootOwnedHubDataIsHandedOver(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	if !s.realUser {
		t.Skip("needs root and FLEET_INSTALLER_TEST_USERS=1, to make a real hub user")
	}
	s.mustRun("hub")
	uid := ownerOf(t, s.hubData)
	// as if it had been run by hand as root: stop the service, hand everything to root
	stop := exec.Command(filepath.Join(s.fakeBin, "systemctl"), "stop", "fleet-hub.service")
	stop.Env = dedupe(s.env())
	if b, err := stop.CombinedOutput(); err != nil {
		t.Fatalf("stopping the hub: %v\n%s", err, b)
	}
	if b, err := exec.Command("chown", "-R", "0:0", s.hubData).CombinedOutput(); err != nil {
		t.Fatalf("chown: %v\n%s", err, b)
	}
	out := s.mustRun("hub")
	if !strings.Contains(out, "Giving the hub's existing data to the user") {
		t.Errorf("the hand-over was not announced:\n%s", out)
	}
	for _, f := range []string{"hub.json", "key.pem", "cert.pem"} {
		if got := ownerOf(t, filepath.Join(s.hubData, f)); got != uid {
			t.Errorf("%s is owned by uid %d, want the hub's user %d", f, got, uid)
		}
	}
}

// An update that was cut short after the new program was put in place leaves
// the old one running. Running the installer again must finish the job.
func TestInterruptedUpdateIsFinishedByTheNextRun(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	s.mustRun("agent")
	restarts := s.countCalls("restart fleet-agent.service")
	pidBefore := readFile(t, filepath.Join(s.state, "fleet-agent.service.pid"))

	// the new program is in place, but the service was never restarted
	rel2 := release(t, "v9.9.10")
	newProgram, err := os.ReadFile(filepath.Join(rel2, "fleet-agent-linux-"+assetArch()))
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(s.bin, "fleet-agent.cut")
	if err := os.WriteFile(tmp, newProgram, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(s.bin, "fleet-agent")); err != nil {
		t.Fatal(err)
	}

	s.baseURL = "file://" + rel2
	out := s.mustRun("agent")
	if !strings.Contains(out, "already installed") {
		t.Errorf("expected the program to count as installed:\n%s", out)
	}
	if n := s.countCalls("restart fleet-agent.service"); n != restarts+1 {
		t.Errorf("the old program is still running and was not restarted (%d -> %d restarts)", restarts, n)
	}
	if pidAfter := readFile(t, filepath.Join(s.state, "fleet-agent.service.pid")); pidAfter == pidBefore {
		t.Error("the agent is still the old process")
	}
	// and a run after that changes nothing
	if again := s.mustRun("agent"); strings.Contains(again, "Restarting") {
		t.Errorf("a finished update was restarted again:\n%s", again)
	}
}

// A service that will not start is an error that shows the program's own
// words, and an update that did it says how to go back.
func TestServiceThatWillNotStart(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	s.mustRun("agent")
	bad := fakeProgramRelease(t, "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'fleet-agent v9.9.11'; exit 0; fi\necho 'boom: could not open the thing' >&2\nexit 3\n")
	s.baseURL = "file://" + bad
	out := s.mustFail("did not start", "agent")
	for _, want := range []string{"did not stay running", "boom: could not open the thing", "--version v9.9.9"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// A computer without a tool the installer relies on is told which one.
func TestMissingToolIsNamed(t *testing.T) {
	needBuild(t)
	for _, tool := range []string{"cmp", "awk"} {
		t.Run(tool, func(t *testing.T) {
			s := newSandbox(t, release(t, "v9.9.9"))
			s.setEnv("PATH=" + s.fakeBin + ":" + pathWithout(t, tool))
			s.mustFail("needs the "+tool+" program", "agent")
			s.nothingInstalled()
		})
	}
}

// Downloads are over https only, with a modern TLS, and redirects cannot lead
// anywhere else: the options are what guarantee it, so they are checked.
func TestDownloadOptionsAreTheSafeOnes(t *testing.T) {
	needLinux(t)
	logArgs := func(t *testing.T, s *sandbox, name, helpText string) string {
		t.Helper()
		dir := t.TempDir()
		args := filepath.Join(s.root, name+".args")
		body := "#!/bin/sh\n"
		if helpText != "" {
			body += "if [ \"$1\" = --help ]; then echo '" + helpText + "'; exit 0; fi\n"
		}
		body += "echo \"$*\" >>" + args + "\nexit 22\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		s.setEnv("PATH=" + dir + ":" + s.fakeBin + ":" + pathWithout(t, "curl", "wget"))
		return args
	}
	t.Run("curl over https", func(t *testing.T) {
		s := newSandbox(t, "/nonexistent-release-folder")
		s.setEnv("FLEET_BASE_URL=https://example.invalid/r")
		args := logArgs(t, s, "curl", "")
		s.mustFail("could not download", "agent")
		got := readFile(t, args)
		for _, want := range []string{"--proto =https", "--proto-redir =https", "--tlsv1.2", "--fail", "https://example.invalid/r/SHA256SUMS"} {
			if !strings.Contains(got, want) {
				t.Errorf("curl was run without %q:\n%s", want, got)
			}
		}
	})
	t.Run("curl from a local folder", func(t *testing.T) {
		s := newSandbox(t, "/nonexistent-release-folder")
		args := logArgs(t, s, "curl", "")
		s.mustFail("could not download", "agent")
		got := readFile(t, args)
		if !strings.Contains(got, "--proto =file") || !strings.Contains(got, "--proto-redir =https") {
			t.Errorf("curl options for a local folder:\n%s", got)
		}
	})
	t.Run("wget over https", func(t *testing.T) {
		s := newSandbox(t, "/nonexistent-release-folder")
		s.setEnv("FLEET_BASE_URL=https://example.invalid/r")
		args := logArgs(t, s, "wget", "  --https-only   follow only secure HTTPS links")
		// no curl at all: pathWithout removed it, and the fake wget is first
		s.mustFail("could not download", "agent")
		got := readFile(t, args)
		if !strings.Contains(got, "--https-only") || !strings.Contains(got, "https://example.invalid/r/SHA256SUMS") {
			t.Errorf("wget was run without --https-only:\n%s", got)
		}
	})
}

// A temporary folder that does not allow running programs is not the
// download's fault, and the message says what to do.
func TestNoexecTemporaryFolderIsExplained(t *testing.T) {
	needLinux(t)
	dir := fakeProgramRelease(t, "#!/bin/sh\necho 'sh: 1: ./fleet-agent: Permission denied'\nexit 126\n")
	s := newSandbox(t, dir)
	out := s.mustFail("TMPDIR=/var/tmp", "agent")
	if !strings.Contains(out, "may not allow running programs") {
		t.Errorf("the explanation is missing:\n%s", out)
	}
	s.nothingInstalled()
}

// --no-service on the hub installs the program and the command, not a service.
func TestNoServiceHub(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	out := s.mustRun("hub", "--no-service")
	if !strings.Contains(out, "Start the hub with") {
		t.Errorf("no instructions to start it:\n%s", out)
	}
	for _, p := range []string{filepath.Join(s.libexec, "fleet-hub"), filepath.Join(s.bin, "fleet-hub")} {
		if !exists(p) {
			t.Errorf("%s is missing", p)
		}
	}
	if exists(s.units) || exists(s.conf) {
		t.Error("--no-service wrote service files")
	}
	if c := s.calls(); len(c) > 1 || c[0] != "" {
		t.Errorf("--no-service used the service manager: %v", c)
	}
}

// The installer runs the old program to ask its version. As root it must not do
// that for a file anyone else could have swapped.
func TestOldProgramIsOnlyRunIfOnlyRootCouldChangeIt(t *testing.T) {
	needBuild(t)
	if os.Geteuid() != 0 {
		t.Skip("the check only applies when the installer runs as root")
	}
	s := newSandbox(t, release(t, "v9.9.9"))
	s.mustRun("agent", "--no-service")
	canary := filepath.Join(s.root, "canary")
	plant := func() {
		script := "#!/bin/sh\ntouch " + canary + "\necho 'fleet-agent v1.0.0'\n"
		p := filepath.Join(s.bin, "fleet-agent")
		if err := os.WriteFile(p+".plant", []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p+".plant", p); err != nil {
			t.Fatal(err)
		}
	}
	// a folder anyone can write to: the program in it is not run
	if err := os.Chmod(s.bin, 0o777); err != nil {
		t.Fatal(err)
	}
	plant()
	out := s.mustRun("agent", "--no-service")
	if exists(canary) {
		t.Fatalf("the installer, as root, ran a program that anyone could have replaced:\n%s", out)
	}
	if !strings.Contains(out, "Installing fleet-agent") {
		t.Errorf("it should have been treated as not installed:\n%s", out)
	}
	if v, _ := exec.Command(filepath.Join(s.bin, "fleet-agent"), "version").Output(); strings.TrimSpace(string(v)) != "fleet-agent v9.9.9" {
		t.Errorf("the planted program was not replaced: %q", v)
	}
	// the same program in a folder only root can write to is asked, as before
	if err := os.Chmod(s.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	plant()
	s.mustRun("agent", "--no-service")
	if !exists(canary) {
		t.Error("a program only root could have put there should still be asked for its version")
	}
}

// The release script and the installers agree on what a release name is.
func TestReleaseScriptRefusesOddNames(t *testing.T) {
	needLinux(t)
	script := filepath.Join(repoRoot, "install", "build-release.sh")
	for _, tag := range []string{"v1.2.3.4", "v0.2.0rc1", "v1.2.3-", "v1x.2.3", "1.2.3", "v1.2", "v1.2.3;id", "v1.2.3-" + strings.Repeat("a", 40), "v1.2.3\nv1.2.3"} {
		out, err := exec.Command("sh", script, tag, filepath.Join(t.TempDir(), "out")).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "build-release.sh:") {
			t.Errorf("tag %q was not refused: %v\n%s", tag, err, out)
		}
	}
}

// When the hub's own command cannot show a setup code, a brand-new hub is not
// told to "sign in with your password" (it has none yet).
func TestSetupCodeFailureIsNotAPasswordPrompt(t *testing.T) {
	needBuild(t)
	s := newSandbox(t, release(t, "v9.9.9"))
	s.setEnv("FLEET_SYSTEMD=no")
	s.mustRun("hub")
	if err := os.WriteFile(filepath.Join(s.hubData, "hub.json"), []byte("this is not a hub's data"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := s.mustRun("hub")
	if strings.Contains(out, "Sign in with your password") {
		t.Errorf("a hub with no working data was told to sign in:\n%s", out)
	}
	for _, want := range []string{"Get the setup code with:", "setup-code", "could not get it itself"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
