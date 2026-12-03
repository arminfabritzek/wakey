package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- test helpers ----------

// fakeSender counts magic packets instead of sending them. onFirst runs
// once, on the first packet, and is used to "boot" the fake target.
type fakeSender struct {
	n       atomic.Int64
	once    sync.Once
	onFirst func()
}

func (f *fakeSender) Send(mac net.HardwareAddr) error {
	if _, err := MagicPacket(mac); err != nil {
		return err
	}
	f.n.Add(1)
	if f.onFirst != nil {
		f.once.Do(func() { go f.onFirst() })
	}
	return nil
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Count(substr string) int { return strings.Count(s.String(), substr) }

var testMAC = net.HardwareAddr{0x00, 0x00, 0x5E, 0x00, 0x53, 0x01}

// freeAddr returns a loopback address with nothing listening on it.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// target is a fake service. handler runs per accepted connection.
type target struct {
	ln       net.Listener
	accepted atomic.Int64
}

func startTarget(t *testing.T, addr string, handler func(net.Conn)) *target {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("start target: %v", err)
	}
	tg := &target{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			tg.accepted.Add(1)
			go func() {
				defer c.Close()
				handler(c)
			}()
		}
	}()
	return tg
}

// echo copies everything back and half-closes when the client does.
func echo(c net.Conn) {
	_, _ = io.Copy(c, c)
	_ = c.(*net.TCPConn).CloseWrite()
}

type proxyOpts struct {
	wakeTimeout time.Duration
	resend      time.Duration
	probe       time.Duration
	allow       []netip.Prefix
}

type testProxy struct {
	addr   string
	sender *fakeSender
	logs   *syncBuffer
	cancel context.CancelFunc
	done   chan error
}

func startProxy(t *testing.T, targetAddr string, sender *fakeSender, o proxyOpts) *testProxy {
	t.Helper()
	if o.wakeTimeout == 0 {
		o.wakeTimeout = 5 * time.Second
	}
	if o.resend == 0 {
		o.resend = time.Hour // tests count wake cycles via packets unless set
	}
	if o.probe == 0 {
		o.probe = 20 * time.Millisecond
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	cfg := Config{AllowCIDRs: o.allow}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Allowed: cfg.Allowed,
		Waker: &Waker{
			Target: targetAddr, MAC: testMAC, Sender: sender,
			WakeTimeout: o.wakeTimeout, ResendEvery: o.resend, ProbeInterval: o.probe,
			Log: log,
		},
		Log:           log,
		ShutdownGrace: 200 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &testProxy{addr: ln.Addr().String(), sender: sender, logs: logs, cancel: cancel, done: make(chan error, 1)}
	go func() { p.done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			t.Error("proxy did not shut down")
		}
	})
	return p
}

func dialProxy(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second)) // never hang a test
	t.Cleanup(func() { _ = c.Close() })
	return c.(*net.TCPConn)
}

// roundTrip sends msg, half-closes and returns everything read back.
func roundTrip(c *net.TCPConn, msg string) (string, error) {
	if _, err := c.Write([]byte(msg)); err != nil {
		return "", err
	}
	if err := c.CloseWrite(); err != nil {
		return "", err
	}
	b, err := io.ReadAll(c)
	return string(b), err
}

// ---------- behaviour tests ----------

func TestTargetAlreadyUp(t *testing.T) {
	tg := startTarget(t, "127.0.0.1:0", echo)
	p := startProxy(t, tg.ln.Addr().String(), &fakeSender{}, proxyOpts{})

	got, err := roundTrip(dialProxy(t, p.addr), "hello")
	if err != nil || got != "hello" {
		t.Fatalf("got %q, %v; want hello", got, err)
	}
	if n := p.sender.n.Load(); n != 0 {
		t.Errorf("sent %d magic packets to a target that was already up", n)
	}
}

func TestTargetDownThenUp(t *testing.T) {
	addr := freeAddr(t)
	sender := &fakeSender{}
	sender.onFirst = func() {
		time.Sleep(200 * time.Millisecond) // "booting"
		startTarget(t, addr, echo)
	}
	p := startProxy(t, addr, sender, proxyOpts{})

	got, err := roundTrip(dialProxy(t, p.addr), "wake up")
	if err != nil || got != "wake up" {
		t.Fatalf("got %q, %v; want %q", got, err, "wake up")
	}
	if n := sender.n.Load(); n != 1 {
		t.Errorf("magic packets = %d, want 1", n)
	}
	if !strings.Contains(p.logs.String(), "target is up") {
		t.Errorf("wake not logged:\n%s", p.logs)
	}
}

func TestMagicPacketIsResentWhileWaiting(t *testing.T) {
	addr := freeAddr(t)
	sender := &fakeSender{}
	sender.onFirst = func() {
		time.Sleep(300 * time.Millisecond)
		startTarget(t, addr, echo)
	}
	p := startProxy(t, addr, sender, proxyOpts{resend: 40 * time.Millisecond})

	if got, err := roundTrip(dialProxy(t, p.addr), "x"); err != nil || got != "x" {
		t.Fatalf("got %q, %v", got, err)
	}
	if n := sender.n.Load(); n < 3 {
		t.Errorf("magic packets = %d, want at least 3 resends during a 300ms boot", n)
	}
}

func TestWakeTimeout(t *testing.T) {
	sender := &fakeSender{}
	p := startProxy(t, freeAddr(t), sender, proxyOpts{wakeTimeout: 200 * time.Millisecond})

	c := dialProxy(t, p.addr)
	start := time.Now()
	b, err := io.ReadAll(c)
	if err != nil && !errors.Is(err, net.ErrClosed) && !isConnReset(err) {
		t.Fatalf("read: %v", err)
	}
	if len(b) != 0 {
		t.Errorf("got %d bytes from a target that never came up", len(b))
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("client was held for %v, want about WAKE_TIMEOUT", d)
	}
	waitFor(t, func() bool { return p.logs.Count("dropped connection") == 1 })
	if !strings.Contains(p.logs.String(), "wake cycle timed out") {
		t.Errorf("timeout not logged:\n%s", p.logs)
	}
	if sender.n.Load() < 1 {
		t.Error("no magic packet was sent")
	}
}

func TestNewWakeCycleAfterTimeout(t *testing.T) {
	sender := &fakeSender{}
	p := startProxy(t, freeAddr(t), sender, proxyOpts{wakeTimeout: 100 * time.Millisecond})

	for i := range 2 {
		_, _ = io.ReadAll(dialProxy(t, p.addr))
		waitFor(t, func() bool { return p.logs.Count("dropped connection") == i+1 })
	}
	if n := sender.n.Load(); n != 2 {
		t.Errorf("magic packets = %d, want 2 (one per wake cycle)", n)
	}
}

func TestConcurrentConnectionsShareOneWakeCycle(t *testing.T) {
	addr := freeAddr(t)
	sender := &fakeSender{}
	sender.onFirst = func() {
		time.Sleep(400 * time.Millisecond)
		startTarget(t, addr, echo)
	}
	p := startProxy(t, addr, sender, proxyOpts{})

	const clients = 20
	var wg sync.WaitGroup
	errs := make(chan error, clients)
	for i := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("tcp", p.addr)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			msg := fmt.Sprintf("client-%d", i)
			got, err := roundTrip(c.(*net.TCPConn), msg)
			if err != nil || got != msg {
				errs <- fmt.Errorf("client %d: got %q, %v", i, got, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := sender.n.Load(); n != 1 {
		t.Errorf("magic packets = %d, want exactly 1 for %d concurrent clients", n, clients)
	}
	if n := p.logs.Count("starting wake cycle"); n != 1 {
		t.Errorf("wake cycles = %d, want 1", n)
	}
}

func TestHalfCloseClientFirst(t *testing.T) {
	// Target answers only after the request side is closed, like a
	// server that reads a request until EOF.
	tg := startTarget(t, "127.0.0.1:0", func(c net.Conn) {
		b, _ := io.ReadAll(c)
		fmt.Fprintf(c, "received %d bytes", len(b))
	})
	p := startProxy(t, tg.ln.Addr().String(), &fakeSender{}, proxyOpts{})

	got, err := roundTrip(dialProxy(t, p.addr), strings.Repeat("a", 100000))
	if err != nil || got != "received 100000 bytes" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestHalfCloseTargetFirst(t *testing.T) {
	// Target sends, closes its write side, and keeps reading. The client
	// must still be able to send after it has seen EOF.
	received := make(chan string, 1)
	tg := startTarget(t, "127.0.0.1:0", func(c net.Conn) {
		_, _ = c.Write([]byte("banner"))
		_ = c.(*net.TCPConn).CloseWrite()
		b, _ := io.ReadAll(c)
		received <- string(b)
	})
	p := startProxy(t, tg.ln.Addr().String(), &fakeSender{}, proxyOpts{})

	c := dialProxy(t, p.addr)
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "banner" {
		t.Fatalf("got %q, %v; want banner then EOF", b, err)
	}
	if _, err := c.Write([]byte("after EOF")); err != nil {
		t.Fatalf("write after target half-close: %v", err)
	}
	_ = c.CloseWrite()
	select {
	case got := <-received:
		if got != "after EOF" {
			t.Errorf("target received %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("target never received data sent after its half-close")
	}
}

func TestAllowCIDRsRejectsWithoutWaking(t *testing.T) {
	// The target is down: a rejected client must not even trigger a wake.
	sender := &fakeSender{}
	deny := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")} // excludes 127.0.0.1
	p := startProxy(t, freeAddr(t), sender, proxyOpts{allow: deny})

	c := dialProxy(t, p.addr)
	start := time.Now()
	b, _ := io.ReadAll(c)
	if len(b) != 0 {
		t.Errorf("rejected client received %d bytes", len(b))
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("rejected client was held for %v, want immediate close", d)
	}
	waitFor(t, func() bool { return p.logs.Count("rejected connection") == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := sender.n.Load(); n != 0 {
		t.Errorf("rejected client caused %d magic packets", n)
	}
}

func TestAllowCIDRsRejectsWithoutDialingTarget(t *testing.T) {
	tg := startTarget(t, "127.0.0.1:0", echo)
	deny := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	p := startProxy(t, tg.ln.Addr().String(), &fakeSender{}, proxyOpts{allow: deny})

	_, _ = io.ReadAll(dialProxy(t, p.addr))
	waitFor(t, func() bool { return p.logs.Count("rejected connection") == 1 })
	if n := tg.accepted.Load(); n != 0 {
		t.Errorf("target saw %d connections from a rejected client", n)
	}
}

func TestAllowCIDRsAcceptsListedSource(t *testing.T) {
	tg := startTarget(t, "127.0.0.1:0", echo)
	allow := []netip.Prefix{
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("127.0.0.0/8"),
	}
	p := startProxy(t, tg.ln.Addr().String(), &fakeSender{}, proxyOpts{allow: allow})

	if got, err := roundTrip(dialProxy(t, p.addr), "ok"); err != nil || got != "ok" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestShutdownDropsWaitingClients(t *testing.T) {
	sender := &fakeSender{}
	p := startProxy(t, freeAddr(t), sender, proxyOpts{wakeTimeout: time.Minute})

	c := dialProxy(t, p.addr)
	waitFor(t, func() bool { return sender.n.Load() == 1 })
	p.cancel()
	select {
	case err := <-p.done:
		p.done <- err // let Cleanup see it as well
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	if b, _ := io.ReadAll(c); len(b) != 0 {
		t.Errorf("got %d bytes", len(b))
	}
}

func TestShutdownClosesActiveRelaysAfterGrace(t *testing.T) {
	tg := startTarget(t, "127.0.0.1:0", echo)
	p := startProxy(t, tg.ln.Addr().String(), &fakeSender{}, proxyOpts{})

	c := dialProxy(t, p.addr)
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	p.cancel()
	select {
	case err := <-p.done:
		p.done <- err
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after the grace period")
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Errorf("active relay closed after %v, before the grace period", d)
	}
}

func TestHealthcheck(t *testing.T) {
	tg := startTarget(t, "127.0.0.1:0", echo)
	sender := &fakeSender{}
	p := startProxy(t, tg.ln.Addr().String(), sender, proxyOpts{})

	if err := checkListening(p.addr); err != nil {
		t.Errorf("healthcheck with a running proxy: %v", err)
	}
	// The health check must not be a connection: no wake, no target dial.
	time.Sleep(100 * time.Millisecond)
	if n := sender.n.Load(); n != 0 {
		t.Errorf("healthcheck sent %d magic packets", n)
	}
	if n := tg.accepted.Load(); n != 0 {
		t.Errorf("healthcheck caused %d target connections", n)
	}

	if err := checkListening(freeAddr(t)); err == nil {
		t.Error("healthcheck passed with nothing listening")
	}
	if err := checkListening("not-an-address"); err == nil {
		t.Error("healthcheck passed with an invalid LISTEN_ADDR")
	}
}

// ---------- unit tests ----------

func TestMagicPacket(t *testing.T) {
	pkt, err := MagicPacket(testMAC)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt) != 102 {
		t.Fatalf("len = %d, want 102", len(pkt))
	}
	if !bytes.Equal(pkt[:6], bytes.Repeat([]byte{0xFF}, 6)) {
		t.Errorf("header = % x", pkt[:6])
	}
	for i := range 16 {
		if got := pkt[6+i*6 : 12+i*6]; !bytes.Equal(got, testMAC) {
			t.Errorf("repetition %d = % x", i, got)
		}
	}
	if _, err := MagicPacket(net.HardwareAddr{1, 2, 3}); err == nil {
		t.Error("accepted a 3-byte MAC")
	}
}

func TestLoadConfig(t *testing.T) {
	valid := map[string]string{
		"LISTEN_ADDR":   "192.0.2.10:11434",
		"TARGET_ADDR":   "192.0.2.20:11434",
		"TARGET_MAC":    "00:00:5E:00:53:01",
		"WOL_BROADCAST": "192.0.2.255:9",
	}
	env := func(over map[string]string) func(string) string {
		m := map[string]string{}
		for k, v := range valid {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}

	cfg, err := LoadConfig(env(nil))
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.WakeTimeout != 120*time.Second || cfg.WOLResend != 10*time.Second || cfg.ProbeInterval != time.Second {
		t.Errorf("defaults = %v %v %v", cfg.WakeTimeout, cfg.WOLResend, cfg.ProbeInterval)
	}
	if len(cfg.AllowCIDRs) != 0 || !cfg.Allowed(netip.MustParseAddr("198.51.100.7")) {
		t.Error("empty ALLOW_CIDRS must allow every source")
	}

	cfg, err = LoadConfig(env(map[string]string{
		"WAKE_TIMEOUT": "90s", "WOL_RESEND": "5s", "PROBE_INTERVAL": "250ms",
		"ALLOW_CIDRS": " 192.0.2.0/25 , 198.51.100.7,2001:db8::/32 ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WakeTimeout != 90*time.Second || cfg.WOLResend != 5*time.Second || cfg.ProbeInterval != 250*time.Millisecond {
		t.Errorf("durations = %v %v %v", cfg.WakeTimeout, cfg.WOLResend, cfg.ProbeInterval)
	}
	for addr, want := range map[string]bool{
		"192.0.2.1":          true,
		"192.0.2.200":        false, // outside /25
		"198.51.100.7":       true,  // bare IP = /32
		"198.51.100.8":       false,
		"::ffff:192.0.2.1":   true, // IPv4-mapped IPv6 is unmapped
		"2001:db8::1":        true,
		"203.0.113.1":        false,
		"::ffff:203.0.113.1": false,
	} {
		if got := cfg.Allowed(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Allowed(%s) = %v, want %v", addr, got, want)
		}
	}

	bad := []struct {
		name string
		over map[string]string
	}{
		{"listen missing", map[string]string{"LISTEN_ADDR": ""}},
		{"listen without host", map[string]string{"LISTEN_ADDR": ":11434"}},
		{"listen hostname", map[string]string{"LISTEN_ADDR": "nas.example:11434"}},
		{"target missing", map[string]string{"TARGET_ADDR": ""}},
		{"target port 0", map[string]string{"TARGET_ADDR": "192.0.2.20:0"}},
		{"mac missing", map[string]string{"TARGET_MAC": ""}},
		{"mac invalid", map[string]string{"TARGET_MAC": "00:00:5E:00:53"}},
		{"mac 8 bytes", map[string]string{"TARGET_MAC": "00:00:5E:00:53:01:02:03"}},
		{"broadcast missing", map[string]string{"WOL_BROADCAST": ""}},
		{"broadcast ipv6", map[string]string{"WOL_BROADCAST": "[2001:db8::ff]:9"}},
		{"timeout invalid", map[string]string{"WAKE_TIMEOUT": "soon"}},
		{"timeout bare number", map[string]string{"WAKE_TIMEOUT": "120"}},
		{"resend zero", map[string]string{"WOL_RESEND": "0s"}},
		{"probe negative", map[string]string{"PROBE_INTERVAL": "-1s"}},
		{"cidr invalid", map[string]string{"ALLOW_CIDRS": "192.0.2.0/24,lan"}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(env(tc.over)); err == nil {
				t.Error("accepted")
			}
		})
	}

	// All problems are reported at once.
	_, err = LoadConfig(func(string) string { return "" })
	for _, name := range []string{"LISTEN_ADDR", "TARGET_ADDR", "TARGET_MAC", "WOL_BROADCAST"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
}

// ---------- small utilities ----------

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func isConnReset(err error) bool {
	return err != nil && strings.Contains(err.Error(), "connection reset")
}
