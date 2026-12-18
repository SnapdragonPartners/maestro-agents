package apphost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

// The server's limits. A launcher may kill the process 5 seconds after it
// asks it to stop, so requests get less.
const (
	stopGrace      = 3 * time.Second
	headerTimeout  = 10 * time.Second
	readTimeout    = 30 * time.Second
	writeTimeout   = 30 * time.Second
	idleTimeout    = 2 * time.Minute
	maxHeaderBytes = 32 << 10
)

// The health check's timing: a read every healthEvery, and a store that
// has not answered for healthStale is unavailable.
const (
	healthEvery = 2 * time.Second
	healthStale = 10 * time.Second
)

type state int

const (
	// stateSetup is a workspace with no configuration yet.
	stateSetup state = iota
	stateRunning
	stateStopping
)

// process is one app host process: its listener, its server, and the
// workspace it owns once there is one.
type process struct {
	program *standalone.AppProgram
	ln      net.Listener
	srv     *server
	logger  *slog.Logger
	stderr  io.Writer
	// runCtx is the workspace's: its watch, the health check and a
	// setup's open. It ends when the process is told to stop.
	runCtx  context.Context //nolint:containedctx // the process's life
	stopRun context.CancelFunc
	// ran receives the workspace's Run's end.
	ran chan error
	ws  atomic.Pointer[standalone.Workspace]
	dir string
	// healthy is when the store last answered, in Unix nanoseconds.
	healthy atomic.Int64
	// writeTimeout is the constant but in tests.
	writeTimeout time.Duration
	work         sync.WaitGroup
	// writes are the answers and requests to stop a run being recorded.
	writes sync.WaitGroup
	mu     sync.Mutex
	state  state
}

// newProcess opens a configured workspace and builds the server; a
// workspace with no configuration starts in setup.
func newProcess(ctx context.Context, p *standalone.AppProgram, dir, token string, ln net.Listener, stderr io.Writer) (*process, error) {
	// Resolved once, for the open, a setup and the folders a page shows.
	abs, err := standalone.ResolveWorkspace(dir)
	if err != nil {
		return nil, err //nolint:wrapcheck // names the folder
	}
	h := &process{
		program: p, ln: ln, stderr: stderr, dir: abs, ran: make(chan error, 1), writeTimeout: writeTimeout,
		logger: slog.New(slog.NewTextHandler(stderr, nil)),
	}
	if h.srv, err = newServer(h, token, ln.Addr().String()); err != nil {
		return nil, err
	}
	runCtx, stopRun := context.WithCancel(ctx)
	h.runCtx, h.stopRun = runCtx, stopRun
	ws, err := standalone.OpenWorkspace(runCtx, *p, abs, stderr)
	switch {
	case errors.Is(err, standalone.ErrNotConfigured):
		// Only now: what setup could not offer is no concern of a
		// workspace already configured.
		if h.srv.options, err = p.Setup(); err != nil {
			h.stopRun()
			return nil, err //nolint:wrapcheck // names the agents
		}
		return h, nil
	case err != nil:
		h.stopRun()
		return nil, err //nolint:wrapcheck // says what would not open
	}
	h.install(ws)
	return h, nil
}

func (h *process) url() string { return "http://" + h.ln.Addr().String() + "/" }

// install hands the process its workspace, once, and starts it on the
// process's context. It reports false when the process is stopping or has
// one already: the workspace stays the caller's to close.
func (h *process) install(ws *standalone.Workspace) bool {
	// Before the lock: it is the bundles' code.
	mounts := h.srv.renderers(ws)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != stateSetup {
		return false
	}
	h.state = stateRunning
	h.healthy.Store(time.Now().UnixNano()) // it just opened
	h.srv.mounts.Store(&mounts)
	h.ws.Store(ws)
	h.work.Go(func() {
		code, err := ws.Run(h.runCtx)
		if err == nil && code != standalone.ExitComplete {
			err = fmt.Errorf("exit %d", code)
		}
		h.ran <- err
	})
	h.work.Go(func() { h.checkHealth(ws) })
	return true
}

// checkHealth reads the store every healthEvery. It is the only reader,
// so a store that blocks holds one goroutine, never a request.
func (h *process) checkHealth(ws *standalone.Workspace) {
	tick := time.NewTicker(healthEvery)
	defer tick.Stop()
	for {
		select {
		case <-h.runCtx.Done():
			return
		case <-tick.C:
		}
		if err := ws.Check(h.runCtx); err == nil {
			h.healthy.Store(time.Now().UnixNano())
		}
	}
}

// storeHealth is /healthz's answer about the store.
func (h *process) storeHealth() string {
	switch {
	case h.ws.Load() == nil:
		return "unconfigured"
	case time.Since(time.Unix(0, h.healthy.Load())) > healthStale:
		return "unavailable"
	}
	return "ok"
}

// serve serves until ctx ends, or the server or the workspace stops on
// its own, then stops everything. ready runs once requests are being
// served.
func (h *process) serve(ctx context.Context, ready func() error) error {
	reqCtx, endRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer endRequests()
	inflight := newGate()
	hs := &http.Server{
		Handler:           inflight.wrap(h.srv),
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      h.writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(h.logger.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
		// The server would answer "OPTIONS *" itself, past every check.
		DisableGeneralOptionsHandler: true,
	}
	served := make(chan error, 1)
	go func() { served <- hs.Serve(h.ln) }()
	err := ready()
	if err == nil {
		select {
		case <-ctx.Done():
		case serr := <-served:
			err = &stoppedError{fmt.Sprintf("the server stopped: %v", serr)}
		case rerr := <-h.ran:
			// A signal can end the watch before this select sees it.
			if ctx.Err() == nil {
				err = &stoppedError{fmt.Sprintf("the workspace stopped and must be reopened: %v", rerr)}
			}
		}
	}
	h.stop(context.WithoutCancel(ctx), hs, endRequests, inflight)
	return err
}

// stop ends the watch and stops taking requests at once, gives those in
// flight stopGrace, then ends their contexts and closes their
// connections, which frees a handler stuck on a client that stopped
// sending or reading. It closes the workspace once every handler and the
// watch, at its step boundary, have returned. ctx is not the process's,
// which has ended.
func (h *process) stop(ctx context.Context, hs *http.Server, endRequests context.CancelFunc, inflight *gate) {
	h.mu.Lock()
	h.state = stateStopping
	h.mu.Unlock()
	h.stopRun()
	grace, cancel := context.WithTimeout(ctx, stopGrace)
	defer cancel()
	if err := hs.Shutdown(grace); err != nil {
		endRequests()
		_ = hs.Close()
	}
	inflight.closeAndWait()
	h.writes.Wait()
	// The health check is joined too. A read of its that is stuck waits for
	// the store's lock or holds it, and Close needs that lock itself, so not
	// joining it would end no stop sooner.
	h.work.Wait()
	if ws := h.ws.Load(); ws != nil {
		_ = ws.Close()
	}
}

// gate counts the requests being handled. Once closed it lets none in,
// and closeAndWait returns when the last has left: http.Server's Close
// does not wait for handlers.
type gate struct {
	idle   *sync.Cond
	mu     sync.Mutex
	n      int
	closed bool
}

func newGate() *gate {
	g := &gate{}
	g.idle = sync.NewCond(&g.mu)
	return g
}

func (g *gate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.enter() {
			http.Error(w, "stopping", http.StatusServiceUnavailable)
			return
		}
		defer g.leave()
		next.ServeHTTP(w, r)
	})
}

func (g *gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.n++
	return true
}

func (g *gate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n--
	g.idle.Broadcast()
}

func (g *gate) closeAndWait() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	for g.n > 0 {
		g.idle.Wait()
	}
}
