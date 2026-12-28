// Package httpserver is the HTTP shell of the process: liveness, readiness, metrics, the mount
// points features add routes to, and a server that stops gracefully. It knows no feature.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// ReservedPaths are the operational endpoints. No feature may mount a route on them.
var ReservedPaths = [...]string{"/healthz", "/readyz", "/metrics"}

// CheckNotReserved fails when path is an operational endpoint.
func CheckNotReserved(path string) error {
	for _, r := range ReservedPaths {
		if path == r {
			return fmt.Errorf("path %s is reserved for the operational endpoints", path)
		}
	}
	return nil
}

// Probe is one dependency check behind /readyz. Name is a fixed identifier: it is the only thing
// a failed /readyz reveals.
type Probe struct {
	Name  string
	Check func(context.Context) error
}

// Ops configures /readyz and /metrics. Readiness covers only what the service cannot work
// without (PostgreSQL, Redis); Discord and ESI outages never make it fail.
type Ops struct {
	Probes  []Probe
	Timeout time.Duration // bounds every probe; zero means two seconds
	Metrics func(context.Context) string
}

// Mount adds a route. Pattern uses net/http mux syntax ("GET /path"); Aliases are further
// patterns served by the same handler.
type Mount struct {
	Pattern string
	Aliases []string
	Handler http.Handler
}

// New builds the handler and panics on an invalid mount. Start-up code uses Build.
func New(ops Ops, mounts ...Mount) http.Handler {
	h, err := Build(ops, mounts...)
	if err != nil {
		panic(err)
	}
	return h
}

// Build builds the handler, reporting a conflicting or malformed mount as an error.
func Build(ops Ops, mounts ...Mount) (h http.Handler, err error) {
	defer func() {
		if r := recover(); r != nil {
			h, err = nil, fmt.Errorf("invalid route registration: %v", r)
		}
	}()
	timeout := ops.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		failing := failingProbes(r.Context(), ops.Probes, timeout)
		if len(failing) == 0 {
			_, _ = w.Write([]byte("ready"))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		msg := "not ready: "
		for i, n := range failing {
			if i > 0 {
				msg += ", "
			}
			msg += n
		}
		_, _ = w.Write([]byte(msg))
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if ops.Metrics != nil {
			_, _ = w.Write([]byte(ops.Metrics(r.Context())))
		}
	})
	for _, m := range mounts {
		mux.Handle(m.Pattern, m.Handler)
		for _, a := range m.Aliases {
			mux.Handle(a, m.Handler)
		}
	}
	return mux, nil
}

func failingProbes(ctx context.Context, probes []Probe, timeout time.Duration) []string {
	type result struct {
		name string
		ok   bool
	}
	out := make([]result, len(probes))
	var wg sync.WaitGroup
	for i, p := range probes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- p.Check(c) }()
			select {
			case err := <-done:
				out[i] = result{p.Name, err == nil}
			case <-c.Done():
				out[i] = result{p.Name, false}
			}
		}()
	}
	wg.Wait()
	var failing []string
	for _, r := range out {
		if !r.ok {
			failing = append(failing, r.name)
		}
	}
	return failing
}

// Listen binds addr and names the address in the error.
func Listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("cannot bind %s: %w", addr, err)
	}
	return ln, nil
}

const flushWindow = time.Second

// Serve serves h on ln until ctx is cancelled, then waits up to grace for in-flight requests.
// Requests still running after grace are cancelled through their context and the client gets 503.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, grace time.Duration) error {
	hard, hardStop := context.WithCancel(context.Background())
	defer hardStop()
	srv := &http.Server{
		Handler:           raceHardStop(h, hard.Done()),
		BaseContext:       func(net.Listener) context.Context { return hard },
		ReadHeaderTimeout: 10 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	gctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(gctx); err != nil {
		hardStop()
		fctx, cancelFlush := context.WithTimeout(context.Background(), flushWindow)
		defer cancelFlush()
		if err := srv.Shutdown(fctx); err != nil {
			_ = srv.Close()
		}
	}
	if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// raceHardStop answers 503 for a request still running when hard closes, without waiting for a
// handler that ignores its context for longer than the server's flush window.
func raceHardStop(next http.Handler, hard <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gw := &guardedWriter{dst: w, header: http.Header{}}
		done := make(chan any, 1)
		go func() {
			defer func() { done <- recover() }()
			next.ServeHTTP(gw, r)
		}()
		select {
		case p := <-done:
			gw.flush()
			if p != nil {
				panic(p)
			}
		case <-hard:
			gw.expire()
		}
	})
}

// guardedWriter buffers headers so the hard-stop path can answer 503 safely while a handler is
// still running. After expire, further writes from the handler are dropped.
type guardedWriter struct {
	mu      sync.Mutex
	dst     http.ResponseWriter
	header  http.Header
	status  int
	started bool
	expired bool
}

func (g *guardedWriter) Header() http.Header { return g.header }

func (g *guardedWriter) start(status int) {
	if g.started {
		return
	}
	g.started = true
	for k, v := range g.header {
		g.dst.Header()[k] = v
	}
	g.dst.WriteHeader(status)
}

func (g *guardedWriter) WriteHeader(status int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.expired {
		g.start(status)
	}
}

func (g *guardedWriter) Write(b []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.expired {
		return 0, http.ErrHandlerTimeout
	}
	g.start(http.StatusOK)
	return g.dst.Write(b)
}

func (g *guardedWriter) flush() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.start(http.StatusOK)
}

func (g *guardedWriter) expire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.expired = true
	if !g.started {
		g.started = true
		g.dst.WriteHeader(http.StatusServiceUnavailable)
	}
}
