package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	rls "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
)

func main() {
	configPath := flag.String("config", "/etc/budget/config.json", "budget configuration path")
	check := flag.Bool("check", false, "validate configuration and exit")
	flag.Parse()
	if err := run(*configPath, *check); err != nil {
		slog.Error("budget service exited", "error", err)
		os.Exit(1)
	}
}

func run(configPath string, check bool) error {
	file, err := os.Open(configPath)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(file)
	file.Close()
	if err != nil {
		return err
	}
	if check {
		for _, b := range cfg.Budgets {
			mode := "enforce"
			if b.inCountMode(cfg.CountMode) {
				mode = "count"
			}
			fmt.Printf("budget=%s window=%s mode=%s\n", b.ID, b.Window, mode)
		}
		return nil
	}
	options, err := redis.ParseURL(os.Getenv("REDIS_URL"))
	if err != nil {
		return errors.New("REDIS_URL must be a valid Redis connection URL")
	}
	options.MaxRetries = -1
	options.DialerRetries = 1
	options.ContextTimeoutEnabled = true
	options.DialTimeout = 200 * time.Millisecond
	options.ReadTimeout = 250 * time.Millisecond
	options.WriteTimeout = 250 * time.Millisecond
	store := redis.NewClient(options)
	defer store.Close()

	registry := prometheus.NewRegistry()
	rlServer := &service{cfg: cfg, redis: store, now: time.Now, metrics: newMetrics(registry, cfg)}
	registry.MustRegister(rlServer)

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", redisReadiness(store))
	monitor := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	grpcListener, err := net.Listen("tcp", ":8081")
	if err != nil {
		return err
	}
	defer grpcListener.Close()
	metricsListener, err := net.Listen("tcp", ":9090")
	if err != nil {
		return err
	}
	defer metricsListener.Close()
	rpc := grpc.NewServer(grpc.MaxRecvMsgSize(16 * 1024))
	rls.RegisterRateLimitServiceServer(rpc, rlServer)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErrors := make(chan error, 2)
	go func() { serveErrors <- rpc.Serve(grpcListener) }()
	go func() { serveErrors <- monitor.Serve(metricsListener) }()
	slog.Info("budget service listening", "domain", cfg.Domain, "budgets", len(cfg.Budgets), "countMode", cfg.CountMode)
	select {
	case err := <-serveErrors:
		rpc.Stop()
		monitor.Close()
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
		rpc.GracefulStop()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return monitor.Shutdown(shutdown)
	}
}

func redisReadiness(store *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 250*time.Millisecond)
		defer cancel()
		if err := store.Ping(ctx).Err(); err != nil {
			http.Error(w, "budget storage unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}
