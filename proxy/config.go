package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// Config is the complete runtime configuration. It is read only from
// environment variables; there is no config file and no management API.
type Config struct {
	ListenAddr    netip.AddrPort
	TargetAddr    netip.AddrPort
	TargetMAC     net.HardwareAddr
	WOLBroadcast  netip.AddrPort
	WakeTimeout   time.Duration
	WOLResend     time.Duration
	ProbeInterval time.Duration
	AllowCIDRs    []netip.Prefix // empty means: allow every source address
}

const (
	defaultWakeTimeout   = 120 * time.Second
	defaultWOLResend     = 10 * time.Second
	defaultProbeInterval = 1 * time.Second
)

// LoadConfig builds a Config from a getenv-style lookup function and
// returns every problem it finds at once, so a misconfigured container
// fails with one complete error message.
func LoadConfig(getenv func(string) string) (Config, error) {
	var cfg Config
	var errs []error

	var err error
	if cfg.ListenAddr, err = parseAddrPort(getenv, "LISTEN_ADDR"); err != nil {
		errs = append(errs, err)
	}
	if cfg.TargetAddr, err = parseAddrPort(getenv, "TARGET_ADDR"); err != nil {
		errs = append(errs, err)
	}
	if cfg.WOLBroadcast, err = parseAddrPort(getenv, "WOL_BROADCAST"); err != nil {
		errs = append(errs, err)
	} else if !cfg.WOLBroadcast.Addr().Is4() {
		errs = append(errs, errors.New("WOL_BROADCAST: must be an IPv4 address (Wake-on-LAN is an IPv4 broadcast)"))
	}

	if v := strings.TrimSpace(getenv("TARGET_MAC")); v == "" {
		errs = append(errs, errors.New("TARGET_MAC: required"))
	} else if mac, perr := net.ParseMAC(v); perr != nil || len(mac) != 6 {
		errs = append(errs, fmt.Errorf("TARGET_MAC: %q is not a 6-byte MAC address", v))
	} else {
		cfg.TargetMAC = mac
	}

	if cfg.WakeTimeout, err = parseDuration(getenv, "WAKE_TIMEOUT", defaultWakeTimeout); err != nil {
		errs = append(errs, err)
	}
	if cfg.WOLResend, err = parseDuration(getenv, "WOL_RESEND", defaultWOLResend); err != nil {
		errs = append(errs, err)
	}
	if cfg.ProbeInterval, err = parseDuration(getenv, "PROBE_INTERVAL", defaultProbeInterval); err != nil {
		errs = append(errs, err)
	}

	if cfg.AllowCIDRs, err = parseCIDRs(getenv("ALLOW_CIDRS")); err != nil {
		errs = append(errs, err)
	}

	return cfg, errors.Join(errs...)
}

// parseAddrPort requires a literal ip:port. Hostnames are rejected on
// purpose: no DNS lookups, nothing to spoof, easy to audit.
func parseAddrPort(getenv func(string) string, name string) (netip.AddrPort, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return netip.AddrPort{}, fmt.Errorf("%s: required (format ip:port)", name)
	}
	ap, err := netip.ParseAddrPort(v)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%s: %q is not a literal ip:port", name, v)
	}
	if ap.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("%s: port must not be 0", name)
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
}

func parseDuration(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a duration (examples: 500ms, 10s, 2m)", name, v)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: must be greater than zero", name)
	}
	return d, nil
}

// parseCIDRs accepts a comma-separated list of prefixes. A bare address
// is treated as a single-host prefix (/32 or /128).
func parseCIDRs(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(part); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		return nil, fmt.Errorf("ALLOW_CIDRS: %q is neither a CIDR nor an IP address", part)
	}
	return out, nil
}

// Allowed reports whether a client address may use the proxy.
func (c Config) Allowed(addr netip.Addr) bool {
	if len(c.AllowCIDRs) == 0 {
		return true
	}
	addr = addr.Unmap()
	for _, p := range c.AllowCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
