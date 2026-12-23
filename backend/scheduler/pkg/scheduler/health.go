package scheduler

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

func (s *Scheduler) SetReady(ready bool) { s.ready.Store(ready) }

func (s *Scheduler) SetLeader(leader bool) { s.leader.Store(leader) }

func (s *Scheduler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		active, backoff, inflight := s.queue.Depths()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		leader := 0
		if s.leader.Load() {
			leader = 1
		}
		fmt.Fprintf(w, "# TYPE ebs_scheduler_leader gauge\nebs_scheduler_leader %d\n", leader)
		fmt.Fprintf(w,
			"scheduler_queue_depth{queue=\"active\"} %d\n"+
				"scheduler_queue_depth{queue=\"backoff\"} %d\n"+
				"scheduler_queue_depth{queue=\"inflight\"} %d\n",
			active, backoff, inflight,
		)
		s.metrics.write(w, s.cache.AssumedCount())
	})
	return mux
}

func (s *Scheduler) RunHealth(ctx context.Context) error {
	server := &http.Server{Addr: s.options.HealthAddress, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return fmt.Errorf("health server: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
}
