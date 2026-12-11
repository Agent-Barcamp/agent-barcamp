package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// Migrate applies the database migrations and returns.
func Migrate(ctx context.Context, databaseURL string) error {
	pool, err := store.Connect(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	return store.New(pool, nil).Migrate(ctx)
}

// Run serves the API and the metrics until ctx ends, then shuts down.
func Run(ctx context.Context, cfg Config, log *slog.Logger) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	access, tasks, err := cfg.Providers()
	if err != nil {
		return err
	}
	serviceAccounts, err := cfg.ServiceAccounts()
	if err != nil {
		return fmt.Errorf("in-cluster agents: %w", err)
	}
	sessionConfig, err := cfg.LoadSessionConfig()
	if err != nil {
		return fmt.Errorf("session configuration: %w", err)
	}
	pool, err := store.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	fan := fanout.NewPostgres(pool, log)
	st := store.New(pool, fan)
	if cfg.Migrate {
		if err := st.Migrate(ctx); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	if err := st.EnsurePartitions(ctx, time.Now(), partitionsAhead); err != nil {
		return err
	}
	if _, err := st.EnsureRoom(ctx, api.RoomGeneral, cfg.GeneralRoom, ""); err != nil {
		return err
	}
	var enrol auth.TokenVerifier
	if cfg.OIDCIssuer != "" {
		enrol = auth.NewOIDC(auth.OIDCConfig{
			Issuer: cfg.OIDCIssuer, Audience: cfg.OIDCAudience,
			PersonClaim: cfg.OIDCPersonClaim, GroupsClaim: cfg.OIDCGroupsClaim, NameClaim: cfg.OIDCNameClaim,
		})
	}
	if cfg.DevAuth {
		log.Warn("development authentication is on: anyone can act as anyone")
	}
	objects, scanner, summarizer, err := cfg.Memory()
	if err != nil {
		return err
	}
	deps := Deps{
		Store: st, Fanout: fan, Access: access, Tasks: tasks, SessionConfig: sessionConfig, Enrolment: enrol,
		ServiceAccounts: serviceAccounts, Scanner: scanner, Summarizer: summarizer, Metrics: NewMetrics(), Log: log,
	}
	if objects != nil {
		checkCtx, done := context.WithTimeout(ctx, 30*time.Second)
		err := objects.Check(checkCtx)
		done()
		if err != nil {
			return err
		}
		deps.Objects = objects
	}
	webClient, err := cfg.identityClients(&deps)
	if err != nil {
		return err
	}
	srv := New(cfg, deps)
	handler, err := srv.withWeb(webClient)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		_ = fan.Run(ctx)
	}()
	select {
	case <-fan.Ready():
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return errors.New("event listener did not start within 30s")
	}

	apiLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	metricsLn, err := net.Listen("tcp", cfg.MetricsListen)
	if err != nil {
		_ = apiLn.Close()
		return err
	}
	// Event streams run until their base context ends, so shutdown cancels
	// it before waiting for requests.
	streams, stopStreams := context.WithCancel(context.WithoutCancel(ctx))
	defer stopStreams()
	apiSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return streams },
	}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", srv.Metrics.Handler())
	metricsSrv := &http.Server{Handler: metricsMux, ReadHeaderTimeout: 10 * time.Second}

	errc := make(chan error, 2)
	go func() { errc <- apiSrv.Serve(apiLn) }()
	go func() { errc <- metricsSrv.Serve(metricsLn) }()
	srv.StartJobs(ctx)
	log.Info("serving", "listen", apiLn.Addr().String(), "metrics", metricsLn.Addr().String())

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errc:
	}
	cancel()
	stopStreams()
	shutdownCtx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	_ = apiSrv.Shutdown(shutdownCtx)
	_ = metricsSrv.Shutdown(shutdownCtx)
	<-listenerDone
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return serveErr
}
