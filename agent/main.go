package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// defaultAddr listens on this machine only. Reaching the agent from another
// computer is a deliberate choice (FLEET_AGENT_ADDR), not the default.
const defaultAddr = "127.0.0.1:9400"

const usage = `fleet-agent: rig agent

  fleet-agent             run the agent (same as "fleet-agent run")
  fleet-agent join <code> pair this rig with your hub (get the code from the
                          hub's dashboard: Add a rig)
  fleet-agent leave       stop reporting to the hub
  fleet-agent token       print the access token the web page and API need
  fleet-agent token rotate
                          replace the token; the old one stops working at once
  fleet-agent version     show which version this is
  fleet-agent help        show this text

Run "join", "leave" and "token" as the same user, with the same
FLEET_AGENT_DATA, as the agent itself (for a system service that usually means
sudo).

Settings (environment):
  FLEET_AGENT_ADDR   listen address, default ` + defaultAddr + `
  FLEET_AGENT_DATA   data folder (token, plan.json, miners/, logs/)
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-agent:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	cmd := "run"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "run":
		return serve(stdout)
	case "token":
		return tokenCmd(args, stdout, stderr)
	case "join":
		return joinCmd(args, stdout)
	case "leave":
		if len(args) != 0 {
			return fmt.Errorf("usage: fleet-agent leave")
		}
		return leaveCmd(stdout)
	case "version", "--version":
		if len(args) != 0 {
			return fmt.Errorf("usage: fleet-agent version")
		}
		fmt.Fprintf(stdout, "fleet-agent %s\n", Version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
	}
}

func openLayout() (dataLayout, error) {
	root, err := defaultDataDir()
	if err != nil {
		return dataLayout{}, err
	}
	layout := newLayout(root)
	return layout, layout.prepare()
}

// tokenCmd prints or rotates the token of the agent that uses this data folder.
// It never creates one: a token made in a folder no agent uses would be
// rejected by the real agent, and rotating it would revoke nothing.
func tokenCmd(args []string, stdout, stderr io.Writer) error {
	rotate := false
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "rotate":
		rotate = true
	default:
		return fmt.Errorf("usage: fleet-agent token [rotate]")
	}
	root, err := defaultDataDir()
	if err != nil {
		return err
	}
	layout := newLayout(root)
	if _, err := os.Stat(layout.TokenFile); err != nil {
		hint := "The agent creates its token the first time it starts; start it once, then run this again."
		if os.Geteuid() != 0 {
			if _, serr := os.Stat("/var/lib/fleet-agent"); serr == nil {
				hint = "A system-wide agent keeps its data in /var/lib/fleet-agent; try: sudo fleet-agent token"
			}
		}
		return fmt.Errorf("no access token at %s.\n%s\nTo look in another folder, set FLEET_AGENT_DATA.", layout.TokenFile, hint)
	}
	var tok string
	if rotate {
		if tok, err = rotateToken(layout.TokenFile); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "Replaced the token in %s. The old one stopped working at once; sign in again with this one.\n", layout.TokenFile)
	} else {
		if tok, err = readToken(layout.TokenFile); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "Token from %s\n", layout.TokenFile)
	}
	fmt.Fprintln(stdout, tok)
	return nil
}

func isLoopbackAddr(addr string) bool {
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

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func serve(stdout io.Writer) error {
	addr := defaultAddr
	if v := os.Getenv("FLEET_AGENT_ADDR"); v != "" {
		addr = v
	}
	layout, err := openLayout()
	if err != nil {
		return err
	}
	srv, err := newServer(layout)
	if err != nil {
		return err
	}
	token, created, err := ensureToken(layout.TokenFile)
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	// Ready for a stop signal before the first line says the agent is up: a
	// service manager (or a test) that stops it right away must get a clean exit.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	httpSrv := &http.Server{
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}

	log.Printf("fleet agent listening on http://%s", ln.Addr())
	log.Printf("data folder: %s (put miners in %s)", layout.Root, layout.MinersDir)
	if created {
		log.Printf("created a new access token in %s", layout.TokenFile)
	}
	if !isLoopbackAddr(ln.Addr().String()) {
		log.Printf("WARNING: listening beyond this machine over plain HTTP. The access token and everything you send cross the network unencrypted. Use it only on a network you trust, or keep the default %s and reach the agent through an SSH tunnel.", defaultAddr)
	}
	if isTerminal(os.Stdout) {
		fmt.Fprintf(stdout, "\nOpen http://%s/ in a browser and paste the access token to sign in.\n", signInHost(ln.Addr().String()))
		if created {
			fmt.Fprintf(stdout, "Access token (shown once here; `fleet-agent token` prints it again):\n\n  %s\n\n", token)
		} else {
			fmt.Fprintf(stdout, "Run `fleet-agent token` in another terminal to see the access token.\n\n")
		}
	} else {
		log.Printf("run `fleet-agent token` as the user running this agent to see the access token")
	}

	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()
	go newHubLink(srv).run(ctx)
	go srv.resumePlanned(ctx)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := httpSrv.Shutdown(shutdownCtx)
		if errors.Is(err, context.DeadlineExceeded) {
			err = httpSrv.Close()
		}
		return err
	}
}

// signInHost turns a listener address into something a person can open.
func signInHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsUnspecified() {
		return net.JoinHostPort("<this-machine>", port)
	}
	return addr
}
