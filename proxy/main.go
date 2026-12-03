// Command wakey-proxy accepts TCP connections on LISTEN_ADDR, wakes the
// machine behind TARGET_ADDR with Wake-on-LAN if it is not answering, waits
// until it accepts connections and then forwards the connection.
//
// Configuration is read only from environment variables; see README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const shutdownGrace = 5 * time.Second

func main() {
	healthcheck := flag.Bool("healthcheck", false,
		"exit 0 if LISTEN_ADDR is bound by a running proxy, 1 otherwise (for Docker HEALTHCHECK)")
	flag.Parse()

	if *healthcheck {
		if err := checkListening(os.Getenv("LISTEN_ADDR")); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	if cfg.ListenAddr.Addr().IsUnspecified() {
		log.Warn("LISTEN_ADDR is a wildcard address: the proxy is reachable on every interface")
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr.String())
	if err != nil {
		return err
	}

	allow := "any"
	if len(cfg.AllowCIDRs) > 0 {
		parts := make([]string, len(cfg.AllowCIDRs))
		for i, p := range cfg.AllowCIDRs {
			parts[i] = p.String()
		}
		allow = strings.Join(parts, ",")
	}
	log.Info("listening",
		"listen", cfg.ListenAddr, "target", cfg.TargetAddr, "mac", cfg.TargetMAC.String(),
		"wol_broadcast", cfg.WOLBroadcast, "wake_timeout", cfg.WakeTimeout,
		"wol_resend", cfg.WOLResend, "probe_interval", cfg.ProbeInterval, "allow", allow)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	srv := &Server{
		Allowed: cfg.Allowed,
		Waker: &Waker{
			Target:        cfg.TargetAddr.String(),
			MAC:           cfg.TargetMAC,
			Sender:        UDPBroadcastSender{Addr: cfg.WOLBroadcast},
			WakeTimeout:   cfg.WakeTimeout,
			ResendEvery:   cfg.WOLResend,
			ProbeInterval: cfg.ProbeInterval,
			Log:           log,
		},
		Log:           log,
		ShutdownGrace: shutdownGrace,
	}
	err = srv.Serve(ctx, ln)
	log.Info("stopped")
	return err
}

// checkListening reports whether something already holds LISTEN_ADDR.
// It tries to bind the address itself instead of connecting to it: a
// connection would be accepted by the proxy and wake the target on every
// health check. EADDRINUSE means the proxy's listener is bound.
func checkListening(listenAddr string) error {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return fmt.Errorf("LISTEN_ADDR %q is not a literal ip:port", listenAddr)
	}
	ln, err := net.Listen("tcp", ap.String())
	if err == nil {
		_ = ln.Close()
		return fmt.Errorf("nothing is listening on %s", ap)
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil
	}
	return err
}
