package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/config"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/runner"
	"github.com/MeetPerfect/estuary-console/internal/store"
	"github.com/MeetPerfect/estuary-console/internal/web"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var ag agent.Agent
	if cfg.UseLLM() {
		ag = agent.LLMAgent{
			BaseURL:   cfg.LLMBaseURL,
			APIKey:    cfg.LLMAPIKey,
			Model:     cfg.LLMModel,
			MaxTokens: cfg.MaxTokens,
			Client:    &http.Client{Timeout: cfg.TaskTimeout},
		}
	} else {
		ag = agent.MockAgent{Delay: cfg.MockDelay}
	}

	broker := events.NewBroker()
	rn := runner.New(st, ag, broker, cfg.TaskTimeout, cfg.MaxConcurrency)
	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: web.New(st, rn, broker, cfg.Mode(), web.AuthConfig{
			Password: cfg.AccessPassword, TrustProxyHTTPS: cfg.AuthTrustProxyHTTPS,
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: SSE connections are long-lived.
	}

	go func() {
		log.Printf("Estuary Console listening on %s (mode: %s, db: %s)", cfg.Addr, cfg.Mode(), cfg.DBPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}
