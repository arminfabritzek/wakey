package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"
)

// ErrWakeTimeout is returned when the target did not accept a TCP
// connection within WAKE_TIMEOUT.
var ErrWakeTimeout = errors.New("target did not come up within WAKE_TIMEOUT")

// dialTimeout bounds every single connection attempt to the target,
// both the initial check and each probe while waking.
const dialTimeout = 1 * time.Second

// Waker makes sure the target is reachable. All callers that find the
// target down share a single wake cycle: one magic packet stream, one
// probe loop, one result.
type Waker struct {
	Target        string
	MAC           net.HardwareAddr
	Sender        WOLSender
	WakeTimeout   time.Duration
	ResendEvery   time.Duration
	ProbeInterval time.Duration
	Log           *slog.Logger

	mu    sync.Mutex
	cycle *wakeCycle
}

type wakeCycle struct {
	done chan struct{} // closed when the cycle has finished
	err  error         // nil if the target came up; written before done is closed
}

func (w *Waker) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, "tcp", w.Target)
}

// Connect returns a connection to the target, waking it first if needed.
// wokeFor is how long this caller waited for a wake cycle (0 if the target
// was already up). ctx only cancels this caller's wait, never the shared
// cycle, so one impatient client cannot abort a wake for everybody else.
func (w *Waker) Connect(ctx context.Context) (conn net.Conn, wokeFor time.Duration, err error) {
	if conn, err := w.dial(ctx); err == nil {
		return conn, 0, nil
	}

	start := time.Now()
	c := w.joinCycle()
	select {
	case <-c.done:
	case <-ctx.Done():
		return nil, time.Since(start), ctx.Err()
	}
	if c.err != nil {
		return nil, time.Since(start), c.err
	}
	conn, err = w.dial(ctx)
	return conn, time.Since(start), err
}

// joinCycle returns the running wake cycle or starts a new one.
func (w *Waker) joinCycle() *wakeCycle {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cycle == nil {
		w.cycle = &wakeCycle{done: make(chan struct{})}
		go w.run(w.cycle)
	}
	return w.cycle
}

func (w *Waker) run(c *wakeCycle) {
	start := time.Now()
	w.Log.Info("target down, starting wake cycle", "target", w.Target)

	deadline := time.NewTimer(w.WakeTimeout)
	defer deadline.Stop()
	resend := time.NewTicker(w.ResendEvery)
	defer resend.Stop()
	probe := time.NewTicker(w.ProbeInterval)
	defer probe.Stop()

	packets := 0
	send := func() {
		packets++
		if err := w.Sender.Send(w.MAC); err != nil {
			w.Log.Warn("sending magic packet failed", "err", err)
		}
	}
	send()

loop:
	for {
		select {
		case <-deadline.C:
			c.err = ErrWakeTimeout
			break loop
		case <-resend.C:
			send()
		case <-probe.C:
			ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
			conn, err := w.dial(ctx)
			cancel()
			if err == nil {
				_ = conn.Close()
				break loop
			}
		}
	}

	if c.err != nil {
		w.Log.Warn("wake cycle timed out", "target", w.Target,
			"waited", time.Since(start).Round(time.Millisecond), "packets", packets)
	} else {
		w.Log.Info("target is up", "target", w.Target,
			"wake_duration", time.Since(start).Round(time.Millisecond), "packets", packets)
	}

	// Detach before signalling, so that a caller arriving after this point
	// starts a fresh cycle instead of joining a finished one.
	w.mu.Lock()
	w.cycle = nil
	w.mu.Unlock()
	close(c.done)
}
