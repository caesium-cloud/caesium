package start

import (
	"context"
	"errors"
	"net"
	"net/http"
	httppprof "net/http/pprof"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
)

type pprofServer struct {
	srv      *http.Server
	listener net.Listener
}

func configureRuntimeProfiles(vars env.Environment) {
	if vars.MutexProfileFraction > 0 {
		goruntime.SetMutexProfileFraction(vars.MutexProfileFraction)
	}
	if vars.BlockProfileRate > 0 {
		goruntime.SetBlockProfileRate(vars.BlockProfileRate)
	}
}

func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", httppprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", httppprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", httppprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", httppprof.Trace)
	return mux
}

// startPprofServer binds an isolated net/http/pprof listener on addr when
// non-empty, using a dedicated ServeMux so handlers are never exposed on the
// public API port or http.DefaultServeMux.
func startPprofServer(ctx context.Context, addr string) (*pprofServer, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           newPprofMux(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return &pprofServer{srv: srv, listener: ln}, nil
}

func (p *pprofServer) Addr() string {
	if p == nil || p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

func (p *pprofServer) Serve() error {
	if p == nil {
		return nil
	}
	log.Info("pprof listener started", "addr", p.Addr())
	if err := p.srv.Serve(p.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (p *pprofServer) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	return p.srv.Shutdown(ctx)
}
