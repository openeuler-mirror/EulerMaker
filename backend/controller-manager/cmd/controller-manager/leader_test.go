package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection"

	"controller-manager/pkg/health"
)

func TestLeaseFailover(t *testing.T) {
	client := fake.NewSimpleClientset()
	first := leaseConfig(client.CoordinationV1(), "ebs", "pod-a")
	next := leaseConfig(client.CoordinationV1(), "ebs", "pod-b")
	if first.Lock.Identity() == leaseConfig(client.CoordinationV1(), "ebs", "pod-a").Lock.Identity() {
		t.Fatal("a restarted Pod must not reuse the previous process identity")
	}
	if first.ReleaseOnCancel || first.LeaseDuration != 15*time.Second || first.RenewDeadline != 10*time.Second || first.RetryPeriod != 2*time.Second {
		t.Fatalf("unexpected election defaults: %+v", first)
	}
	for _, cfg := range []*leaderelection.LeaderElectionConfig{&first, &next} {
		cfg.LeaseDuration = 2 * time.Second
		cfg.RenewDeadline = 400 * time.Millisecond
		cfg.RetryPeriod = 30 * time.Millisecond
	}

	start := func(cfg leaderelection.LeaderElectionConfig) (http.Handler, context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		probes := health.New(":0")
		done := make(chan error, 1)
		go func() {
			done <- runWithLeaderElection(ctx, cfg, probes, func(active context.Context) error {
				if status(probes.Handler(), "/readyz").Code != http.StatusServiceUnavailable {
					t.Error("must become unready during initial sync")
				}
				probes.SetReady(true)
				<-active.Done()
				return nil
			})
		}()
		return probes.Handler(), cancel, done
	}
	waitReady := func(h http.Handler, leader string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if status(h, "/readyz").Code == http.StatusOK && status(h, "/healthz").Code == http.StatusOK &&
				strings.Contains(status(h, "/metrics").Body.String(), "ebs_controller_manager_leader "+leader+"\n") {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("expected ready instance with leader=%s", leader)
	}
	stop := func(cancel context.CancelFunc, done <-chan error) {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("election did not stop")
		}
	}

	a, stopA, doneA := start(first)
	waitReady(a, "1")
	b, stopB, doneB := start(next)
	waitReady(b, "0")
	stop(stopA, doneA)
	leases := client.CoordinationV1().Leases("ebs")
	lease, err := leases.Get(t.Context(), "controller-manager", metav1.GetOptions{})
	if err != nil || *lease.Spec.HolderIdentity != first.Lock.Identity() {
		t.Fatalf("previous lease was released early: %v, %v", lease, err)
	}
	waitReady(b, "1")
	lease, err = leases.Get(t.Context(), "controller-manager", metav1.GetOptions{})
	if err != nil || *lease.Spec.HolderIdentity != next.Lock.Identity() {
		t.Fatalf("standby did not take over: %v, %v", lease, err)
	}
	stop(stopB, doneB)
}

func status(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestLeaseReadFailureDoesNotStartControllers(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	probes := health.New(":0")
	var reads int
	client.PrependReactor("get", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 2 {
			if status(probes.Handler(), "/readyz").Code != http.StatusServiceUnavailable {
				t.Error("candidate became ready without observing a lease")
			}
			cancel()
		}
		return true, nil, errors.New("forbidden")
	})
	cfg := leaseConfig(client.CoordinationV1(), "ebs", "pod")
	cfg.RetryPeriod = 20 * time.Millisecond
	err := runWithLeaderElection(ctx, cfg, probes, func(context.Context) error {
		return errors.New("unexpected controller startup")
	})
	if err != nil || reads < 2 {
		t.Fatalf("expected retries and clean candidate shutdown: err=%v reads=%d", err, reads)
	}
}

func TestLeaseRenewalFailureStopsControllers(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("renewal failed")
	})
	cfg := leaseConfig(client.CoordinationV1(), "ebs", "pod")
	cfg.RenewDeadline = 150 * time.Millisecond
	cfg.RetryPeriod = 30 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	probes := health.New(":0")
	var drained atomic.Bool
	err := runWithLeaderElection(ctx, cfg, probes, func(active context.Context) error {
		probes.SetReady(true)
		<-active.Done()
		drained.Store(true)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "lost leadership") || !drained.Load() {
		t.Fatalf("expected shutdown on lease loss: err=%v drained=%v", err, drained.Load())
	}
	if status(probes.Handler(), "/readyz").Code != http.StatusServiceUnavailable {
		t.Fatal("lost leader remained ready")
	}
}

func TestLeaderPropagatesControllerFailure(t *testing.T) {
	cfg := leaseConfig(fake.NewSimpleClientset().CoordinationV1(), "ebs", "pod")
	want := errors.New("initialization failed")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := runWithLeaderElection(ctx, cfg, health.New(":0"), func(context.Context) error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("expected controller error, got %v", err)
	}
}
