package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kkevarms/fleet-manager/internal/buildinfo"
	"github.com/kkevarms/fleet-manager/internal/fsperm"
)

const defaultListen = "0.0.0.0:9500"

const usage = `fleet-hub: the dashboard for your mining rigs

  fleet-hub                 run the hub (same as "fleet-hub run")
  fleet-hub setup-code      make a new setup code (only before a password is set)
  fleet-hub reset-password  forget the dashboard password and make a new setup code
  fleet-hub fingerprint     show the certificate fingerprint rigs will check
  fleet-hub url             show the address of the dashboard
  fleet-hub version         show which version this is
  fleet-hub help            show this text

Settings (environment):
  FLEET_HUB_ADDR       listen address, default ` + defaultListen + `
  FLEET_HUB_ADVERTISE  the name or IP rigs should use to reach this computer
                       (default: this computer's address on your network)
  FLEET_HUB_DATA       data folder (hub.json, certificate)
  FLEET_INSTALL_BASE   where the "Add a rig" command downloads the rig installer
                       from (default: this version's GitHub release)

The dashboard is served over HTTPS with a certificate the hub makes for itself,
so your browser shows a one-time warning. Rigs do not rely on that warning: the
join code carries the certificate's fingerprint and they only talk to a hub
that matches it.
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-hub:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	cmd := "run"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd != "help" && cmd != "-h" && cmd != "--help" && len(args) > 0 {
		return fmt.Errorf("%q takes no arguments\n\n%s", cmd, usage)
	}
	switch cmd {
	case "run":
		return serve(stdout)
	case "setup-code":
		return setupCodeCmd(stdout, false)
	case "reset-password":
		return setupCodeCmd(stdout, true)
	case "fingerprint":
		return fingerprintCmd(stdout)
	case "url":
		return urlCmd(stdout)
	case "version", "--version":
		fmt.Fprintf(stdout, "fleet-hub %s\n", buildinfo.Version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
	}
}

func dataDir() (string, error) {
	return fsperm.DefaultDir("FLEET_HUB_DATA", "fleet-hub", "FleetHub")
}

func prepareDir() (string, error) {
	dir, err := dataDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := fsperm.CheckPrivateDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func printSetupCode(w io.Writer, code string) {
	fmt.Fprintf(w, "\n  Setup code:  %s\n\n  Enter it on the setup page to choose your password.\n  (Lost it? Run: fleet-hub setup-code)\n\n", code)
}

// ensureSetupCode makes a setup code if the hub has no password yet and no
// code. It returns the new code, or "" when nothing was needed.
func ensureSetupCode(st *store) (string, error) {
	var needed bool
	st.view(func(s *state) { needed = s.Admin == nil && s.SetupCode == nil })
	if !needed {
		return "", nil
	}
	code := newSetupCode()
	secret, err := newSetupSecret(code)
	if err != nil {
		return "", err
	}
	made := false
	err = st.update(func(s *state) error {
		if s.Admin == nil && s.SetupCode == nil {
			s.SetupCode = secret
			made = true
		}
		return nil
	})
	if err != nil || !made {
		return "", err
	}
	return code, nil
}

// existingStore opens the hub's data without creating anything: a command that
// quietly made a fresh folder (wrong user, a typo in FLEET_HUB_DATA) would
// change a hub nobody is running and print a code that does not work.
func existingStore() (*store, string, error) {
	dir, err := dataDir()
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, "hub.json")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", fmt.Errorf("there is no hub data at %s.\nStart fleet-hub once first. If your hub keeps its data somewhere else (another user, or FLEET_HUB_DATA), run this the same way as the hub.", dir)
		}
		return nil, "", fmt.Errorf("cannot read the hub data at %s: %w\n(run this as the user that runs the hub)", dir, err)
	}
	if err := fsperm.CheckPrivateDir(dir); err != nil {
		return nil, "", err
	}
	st, err := openStore(path)
	return st, dir, err
}

func setupCodeCmd(stdout io.Writer, reset bool) error {
	st, dir, err := existingStore()
	if err != nil {
		return err
	}
	code := newSetupCode()
	secret, err := newSetupSecret(code)
	if err != nil {
		return err
	}
	// The running hub and this command both rewrite the same file with no lock
	// between them, so check that the change stuck and try again if the hub's
	// own save landed on top of it.
	for try := 0; try < 4; try++ {
		err = st.update(func(s *state) error {
			if s.Admin != nil && !reset {
				return errors.New("this hub already has a password. To choose a new one, run: fleet-hub reset-password")
			}
			s.Admin = nil // forgets the password and, with it, every signed-in browser
			s.SetupCode = secret
			if reset {
				s.Enrollments = nil // join codes made before the reset must not outlive it
			}
			return nil
		})
		if err != nil {
			return err
		}
		time.Sleep(150 * time.Millisecond)
		fresh, err := openStore(filepath.Join(dir, "hub.json"))
		if err != nil {
			return err
		}
		stuck := false
		fresh.view(func(s *state) { stuck = s.Admin == nil && s.SetupCode != nil && s.SetupCode.Hash == secret.Hash })
		if stuck {
			fmt.Fprintf(stdout, "Hub data: %s\n", dir)
			printSetupCode(stdout, code)
			if reset {
				fmt.Fprint(stdout, "The old password no longer works, every browser was signed out, and every open join code was cancelled.\nRigs that already joined stay paired: check the dashboard for any you do not recognise and remove them.\n")
			}
			return nil
		}
	}
	return errors.New("the running hub kept overwriting this change; stop fleet-hub, run this again, then start it")
}

// urlCmd prints the address the dashboard is reached at, worked out the same
// way the running hub does it, so the installer can tell you where to go.
func urlCmd(stdout io.Writer) error {
	listen := os.Getenv("FLEET_HUB_ADDR")
	if listen == "" {
		listen = defaultListen
	}
	advertise, _, err := advertiseHost(listen)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, advertise)
	return nil
}

func fingerprintCmd(stdout io.Writer) error {
	dir, err := dataDir()
	if err != nil {
		return err
	}
	fp, err := storedFingerprint(dir)
	if err != nil {
		return fmt.Errorf("%w (run the hub once first)", err)
	}
	fmt.Fprintln(stdout, fp)
	return nil
}

// tlsNoise drops the "TLS handshake error" lines: browsers and scanners that
// refuse a self-signed certificate would otherwise fill the log with them.
type tlsNoise struct{ w io.Writer }

func (t tlsNoise) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("TLS handshake error")) {
		return len(p), nil
	}
	return t.w.Write(p)
}

func advertiseHost(listen string) (advertise, host string, err error) {
	u, err := advertiseURL(listen, os.Getenv("FLEET_HUB_ADVERTISE"))
	if err != nil {
		return "", "", err
	}
	h, _, _ := net.SplitHostPort(strings.TrimPrefix(u, "https://"))
	return u, h, nil
}

func serve(stdout io.Writer) error {
	dir, err := prepareDir()
	if err != nil {
		return err
	}
	listen := os.Getenv("FLEET_HUB_ADDR")
	if listen == "" {
		listen = defaultListen
	}
	advertise, host, err := advertiseHost(listen)
	if err != nil {
		return err
	}
	base, err := installBase(os.Getenv("FLEET_INSTALL_BASE"))
	if err != nil {
		return err
	}
	cert, fp, err := loadOrCreateTLS(dir, []string{host})
	if err != nil {
		return err
	}
	st, err := openStore(filepath.Join(dir, "hub.json"))
	if err != nil {
		return err
	}
	hb, err := newHub(st, advertise, fp)
	if err != nil {
		return err
	}
	hb.installBase = base

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	// The setup code is made last: it is only shown on the start that makes it, so
	// a start that fails before this point (a bad setting, a port already in use)
	// must not use it up.
	code, err := ensureSetupCode(st)
	if err != nil {
		ln.Close()
		return err
	}
	srv := &http.Server{
		Handler:           hb.handler(),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(tlsNoise{os.Stderr}, "", log.LstdFlags),
	}

	fmt.Fprintf(stdout, "Fleet hub is running.\n\n  Open:         %s\n  Fingerprint:  %s\n", advertise, fp)
	if code != "" {
		printSetupCode(stdout, code)
	} else {
		fmt.Fprintln(stdout)
	}
	if !isLoopback(listen) {
		fmt.Fprintln(stdout, "Anyone on your network can reach this page; it needs the password you choose.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
