package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"modelrouter/internal/admin"
	"modelrouter/internal/config"
	"modelrouter/internal/metrics"
	"modelrouter/internal/openapidoc"
	"modelrouter/internal/proxy"
	"modelrouter/internal/router"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	configPath := flag.String("config", "config.json", "path to JSON config file")
	checkOnly := flag.Bool("check", false, "validate configuration and exit without starting the server")
	flag.Parse()

	cfg, err := config.LoadFile(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *checkOnly {
		log.Printf("configuration valid: %d models, %d route groups, %d backends", len(cfg.Models), len(cfg.RouteGroups), len(cfg.Backends))
		return
	}

	store := router.NewStore(cfg)
	recorder := metrics.NewRecorder()
	influxExporter := metrics.NewInfluxDBExporter(cfg.Metrics.InfluxDB, nil)
	proxyHandler := proxy.NewHandler(store, recorder).WithMetricsExporter(influxExporter)
	adminHandler := admin.NewHandler(store, recorder, *configPath).
		WithClientLimitProvider(proxyHandler).
		WithMetricsExporterStatusProvider(influxExporter).
		WithConfigUpdateHook(func(next *config.Config) {
			influxExporter.Reconfigure(next.Metrics.InfluxDB)
		})

	serve(*addr, routes(proxyHandler, adminHandler), proxyHandler, influxExporter)
}

func routes(proxyHandler *proxy.Handler, adminHandler *admin.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", proxyHandler.Models)
	mux.HandleFunc("/v1/chat/completions", proxyHandler.ChatCompletions)
	mux.HandleFunc("/v1/embeddings", proxyHandler.Embeddings)
	mux.HandleFunc("/openapi.json", openapidoc.Handler())
	mux.HandleFunc("/metrics", adminHandler.Prometheus)
	mux.HandleFunc("/admin/config", adminHandler.Config)
	mux.HandleFunc("/admin/models", adminHandler.Models)
	mux.HandleFunc("/admin/models/", adminHandler.Models)
	mux.HandleFunc("/admin/route-groups", adminHandler.RouteGroups)
	mux.HandleFunc("/admin/route-groups/", adminHandler.RouteGroups)
	mux.HandleFunc("/admin/backends", adminHandler.Backends)
	mux.HandleFunc("/admin/backends/", adminHandler.Backends)
	mux.HandleFunc("/admin/client-keys", adminHandler.ClientKeys)
	mux.HandleFunc("/admin/client-keys/", adminHandler.ClientKeys)
	mux.HandleFunc("/admin/access-groups", adminHandler.AccessGroups)
	mux.HandleFunc("/admin/access-groups/", adminHandler.AccessGroups)
	mux.HandleFunc("/admin/reload", adminHandler.Reload)
	mux.HandleFunc("/admin/overview", adminHandler.Overview)
	mux.HandleFunc("/admin/health", adminHandler.Health)
	mux.HandleFunc("/admin/limits", adminHandler.Limits)
	mux.HandleFunc("/admin/metrics", adminHandler.Metrics)
	mux.HandleFunc("/admin/metrics/", adminHandler.Metrics)
	mux.HandleFunc("/admin/usage", adminHandler.Usage)
	mux.HandleFunc("/admin/usage/", adminHandler.Usage)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func serve(addr string, mux *http.ServeMux, proxyHandler *proxy.Handler, influxExporter *metrics.InfluxDBExporter) {
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("modelrouter listening on %s", addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	proxyHandler.Close()
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer flushCancel()
	if err := influxExporter.Close(flushCtx); err != nil {
		log.Printf("flush InfluxDB metrics: %v", err)
	}
}
