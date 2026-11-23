package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/server"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "schema-version" {
		fmt.Println(server.SchemaVersion())
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		client := http.Client{Timeout: 4 * time.Second}
		response, err := client.Get("http://127.0.0.1:8080/api/v2/health/ready")
		if err != nil {
			os.Exit(1)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	level, err := logLevel(os.Getenv("AA_LOG_LEVEL"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := run(log); err != nil {
		log.Error("server stopped", "reason", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dsn, err := databaseDSN()
	if err != nil {
		return err
	}
	config, err := serverEnvironment()
	if err != nil {
		return err
	}
	db, err := server.OpenDatabase(startup, dsn)
	if err != nil {
		if errors.Is(err, server.ErrSchemaMismatch) {
			return err
		}
		return fmt.Errorf("database startup failed (%T), check DSN, connectivity and migration permissions", err)
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	s, err := server.New(startup, db, config, log)
	if err != nil {
		return err
	}
	defer s.Close()
	address := os.Getenv("AA_LISTEN")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	httpServer := &http.Server{Addr: address, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 32 << 10}
	finished := make(chan error, 1)
	go func() {
		log.Info("listening", "address", address)
		finished <- httpServer.ListenAndServe()
	}()
	go prune(ctx, s, log)
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
		s.BeginDrain()
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdown); err != nil {
			_ = httpServer.Close()
			return err
		}
		return nil
	}
}

func commaList(value string) []string {
	var items []string
	for _, raw := range strings.Split(value, ",") {
		if item := strings.TrimSpace(raw); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func prune(ctx context.Context, s *server.Server, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		work, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := s.PruneExpired(work)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Warn("could not prune expired credentials", "errorType", fmt.Sprintf("%T", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
