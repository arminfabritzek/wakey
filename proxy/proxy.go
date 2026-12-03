package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Server accepts TCP connections, wakes the target if necessary and then
// relays bytes in both directions. It never reads or logs payload; it
// only counts bytes.
type Server struct {
	Allowed       func(netip.Addr) bool
	Waker         *Waker
	Log           *slog.Logger
	ShutdownGrace time.Duration // how long to let open relays finish after SIGTERM

	wg    sync.WaitGroup
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

// Serve runs until ctx is cancelled, then stops accepting, gives open
// connections ShutdownGrace to finish and closes whatever is left.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()

	var serveErr error
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if errors.Is(err, net.ErrClosed) {
				serveErr = err
				break
			}
			s.Log.Warn("accept failed", "err", err)
			time.Sleep(50 * time.Millisecond) // e.g. EMFILE: do not spin
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(ctx, c)
		}()
	}

	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(s.ShutdownGrace):
		s.Log.Info("shutdown grace period over, closing remaining connections")
		s.closeAll()
		<-done
	}
	return serveErr
}

func (s *Server) handle(ctx context.Context, client net.Conn) {
	started := time.Now()
	clientAddr := remoteAddr(client)

	if !s.Allowed(clientAddr.Addr()) {
		_ = client.Close()
		s.Log.Warn("rejected connection: source not in ALLOW_CIDRS", "client", clientAddr)
		return
	}

	s.track(client)
	defer s.untrack(client)

	target, wokeFor, err := s.Waker.Connect(ctx)
	if err != nil {
		_ = client.Close()
		s.Log.Warn("dropped connection: target unavailable", "client", clientAddr,
			"waited", wokeFor.Round(time.Millisecond), "err", err)
		return
	}
	s.track(target)
	defer s.untrack(target)

	up, down := relay(client, target)
	s.Log.Info("connection closed", "client", clientAddr,
		"wake_duration", wokeFor.Round(time.Millisecond),
		"bytes_from_client", up, "bytes_to_client", down,
		"duration", time.Since(started).Round(time.Millisecond))
}

// relay copies bytes in both directions until both directions are done.
//
// Half-close: when one side finishes sending (EOF), only the write half of
// the other connection is shut down, so the reverse direction keeps
// flowing. A real error in either direction closes both connections, so the
// other copy cannot hang. There is deliberately no idle timeout: LLM
// responses can stream for minutes. Dead peers are detected by TCP
// keep-alive, which Go enables by default on both connections.
func relay(client, target net.Conn) (fromClient, toClient int64) {
	var wg sync.WaitGroup
	closeBoth := func() { _ = client.Close(); _ = target.Close() }
	pump := func(dst, src net.Conn, n *int64) {
		defer wg.Done()
		var err error
		*n, err = io.Copy(dst, src)
		if err != nil {
			closeBoth()
			return
		}
		closeWrite(dst)
	}
	wg.Add(2)
	go pump(target, client, &fromClient)
	go pump(client, target, &toClient)
	wg.Wait()
	closeBoth()
	return fromClient, toClient
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func remoteAddr(c net.Conn) netip.AddrPort {
	if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		ap := ta.AddrPort()
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	return netip.AddrPort{}
}

func (s *Server) track(c net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns == nil {
		s.conns = make(map[net.Conn]struct{})
	}
	s.conns[c] = struct{}{}
}

func (s *Server) untrack(c net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

func (s *Server) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.Close()
	}
}
