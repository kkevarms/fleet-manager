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
  fleet-agent token       print the access token the web page and API need
  fleet-agent token rotate
                          replace the token; the old one stops working at once
  fleet-agent help        show this text

Settings (environment):
  FLEET_AGENT_ADDR   listen address, default ` + defaultAddr + `
  FLEET_AGENT_DATA   data folder (token, miners/, logs/)
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-agent:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	cmd := "run"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "run":
		return serve(stdout)
	case "token":
		return tokenCmd(args, stdout)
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

func tokenCmd(args []string, stdout io.Writer) error {
	layout, err := openLayout()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		tok, _, err := ensureToken(layout.TokenFile)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, tok)
	case len(args) == 1 && args[0] == "rotate":
		tok, err := rotateToken(layout.TokenFile)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, tok)
		fmt.Fprintln(os.Stderr, "New token written. The old one no longer works; sign in again with this one.")
	default:
		return fmt.Errorf("usage: fleet-agent token [rotate]")
	}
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
		fmt.Fprintf(stdout, "\nSign in: http://%s/#token=%s\n(or run `fleet-agent token` any time)\n\n", signInHost(ln.Addr().String()), token)
	} else {
		log.Printf("run `fleet-agent token` on this machine to see the access token")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()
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
