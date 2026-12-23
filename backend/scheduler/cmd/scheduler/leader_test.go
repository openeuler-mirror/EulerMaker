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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection"

	ebsv1 "ebs-api/ebs/v1"
	"scheduler/pkg/client"
	"scheduler/pkg/options"
	"scheduler/pkg/scheduler"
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

	start := func(cfg leaderelection.LeaderElectionConfig, api *testAPI) (http.Handler, context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		s := newScheduler(t, api)
		done := make(chan error, 1)
		go func() { done <- runWithLeaderElection(ctx, cfg, s) }()
		return s.Handler(), cancel, done
	}
	waitReady := func(h http.Handler, leader string) {
		t.Helper()
		waitFor(t, func() bool {
			return status(h, "/readyz").Code == http.StatusOK && status(h, "/healthz").Code == http.StatusOK &&
				strings.Contains(status(h, "/metrics").Body.String(), "ebs_scheduler_leader "+leader+"\n")
		})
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

	a, stopA, doneA := start(first, &testAPI{})
	waitReady(a, "1")
	unblock := make(chan struct{})
	standby := &testAPI{waitForRunners: unblock}
	b, stopB, doneB := start(next, standby)
	waitReady(b, "0")
	if standby.lists.Load() != 0 {
		t.Fatal("standby listed EBS resources before election")
	}
	stop(stopA, doneA)
	leases := client.CoordinationV1().Leases("ebs")
	lease, err := leases.Get(t.Context(), "scheduler", metav1.GetOptions{})
	if err != nil || *lease.Spec.HolderIdentity != first.Lock.Identity() {
		t.Fatalf("previous lease was released early: %v, %v", lease, err)
	}
	waitFor(t, func() bool { return standby.lists.Load() >= 2 })
	if status(b, "/readyz").Code != http.StatusServiceUnavailable ||
		strings.Contains(status(b, "/metrics").Body.String(), "scheduler_scheduling_attempts_total") {
		t.Fatal("started scheduling before initial synchronization")
	}
	close(unblock)
	waitReady(b, "1")
	waitFor(t, func() bool {
		return strings.Contains(status(b, "/metrics").Body.String(), `scheduler_scheduling_attempts_total{result="Unschedulable"}`)
	})
	if standby.binds.Load() != 0 {
		t.Fatal("new leader ignored restored Running usage")
	}
	lease, err = leases.Get(t.Context(), "scheduler", metav1.GetOptions{})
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

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for scheduler state")
}

func TestLeaseReadFailureDoesNotSchedule(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	api := &testAPI{}
	s := newScheduler(t, api)
	var reads int
	client.PrependReactor("get", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 2 {
			if status(s.Handler(), "/readyz").Code != http.StatusServiceUnavailable {
				t.Error("candidate became ready without observing a lease")
			}
			cancel()
		}
		return true, nil, errors.New("forbidden")
	})
	cfg := leaseConfig(client.CoordinationV1(), "ebs", "pod")
	cfg.RetryPeriod = 20 * time.Millisecond
	err := runWithLeaderElection(ctx, cfg, s)
	if err != nil || reads < 2 || api.lists.Load() != 0 {
		t.Fatalf("expected retries without scheduling: err=%v reads=%d lists=%d", err, reads, api.lists.Load())
	}
}

func TestLeaseLossCancelsInitialSync(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("renewal failed")
	})
	cfg := leaseConfig(client.CoordinationV1(), "ebs", "pod")
	cfg.RenewDeadline = 400 * time.Millisecond
	cfg.RetryPeriod = 30 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	api := &testAPI{waitForRunners: make(chan struct{})}
	s := newScheduler(t, api)
	err := runWithLeaderElection(ctx, cfg, s)
	if err == nil || !strings.Contains(err.Error(), "lost leadership") {
		t.Fatalf("expected informer shutdown on lease loss: %v", err)
	}
	// Reflector can stop before its asynchronous List observes cancellation.
	waitFor(t, api.canceled.Load)
	if status(s.Handler(), "/readyz").Code != http.StatusServiceUnavailable ||
		!strings.Contains(status(s.Handler(), "/metrics").Body.String(), "ebs_scheduler_leader 0\n") {
		t.Fatal("lost leader remained ready or active")
	}
}

func TestBindForbiddenStopsLeader(t *testing.T) {
	cfg := leaseConfig(fake.NewSimpleClientset().CoordinationV1(), "ebs", "pod")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	api := &testAPI{idleRunner: true}
	s := newScheduler(t, api)
	err := runWithLeaderElection(ctx, cfg, s)
	if !apierrors.IsForbidden(err) || api.binds.Load() != 1 {
		t.Fatalf("expected leader to exit after one forbidden bind: err=%v binds=%d", err, api.binds.Load())
	}
	if status(s.Handler(), "/readyz").Code != http.StatusServiceUnavailable {
		t.Fatal("failed leader still ready")
	}
}

func newScheduler(t *testing.T, api *testAPI) *scheduler.Scheduler {
	t.Helper()
	opts, err := options.Parse([]string{"--apiserver=https://localhost", "--insecure-skip-verify", "--leader-elect"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := scheduler.New(opts, api)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type testAPI struct {
	idleRunner     bool
	waitForRunners <-chan struct{}
	lists          atomic.Int32
	binds          atomic.Int32
	canceled       atomic.Bool
}

func (a *testAPI) Jobs() client.JobInterface { return a }

func (a *testAPI) Runners() client.RunnerInterface { return testRunners{a} }

func pendingJob() ebsv1.Job {
	return ebsv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "p", UID: "j", ResourceVersion: "1"},
		Spec:       ebsv1.JobSpec{Resources: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "1", "memory": "1Gi"}}},
		Status:     ebsv1.JobStatus{Phase: ebsv1.JobPending},
	}
}

func (a *testAPI) List(context.Context, metav1.ListOptions) (*ebsv1.JobList, error) {
	a.lists.Add(1)
	jobs := []ebsv1.Job{pendingJob()}
	if !a.idleRunner {
		running := pendingJob()
		running.Name, running.UID = "running", "r"
		running.Status = ebsv1.JobStatus{Phase: ebsv1.JobRunning, Runner: "node"}
		jobs = append(jobs, running)
	}
	return &ebsv1.JobList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: jobs}, nil
}

func (a *testAPI) Watch(context.Context, metav1.ListOptions) (watch.Interface, error) {
	return watch.NewRaceFreeFake(), nil
}

func (a *testAPI) Get(context.Context, string, string, metav1.GetOptions) (*ebsv1.Job, error) {
	job := pendingJob()
	return &job, nil
}

func (a *testAPI) UpdateStatus(context.Context, string, string, *ebsv1.Job, metav1.UpdateOptions) (*ebsv1.Job, error) {
	a.binds.Add(1)
	return nil, apierrors.NewForbidden(ebsv1.SchemeGroupVersion.WithResource("jobs").GroupResource(), "pending", errors.New("bind forbidden"))
}

type testRunners struct{ *testAPI }

func (r testRunners) List(ctx context.Context, _ metav1.ListOptions) (*ebsv1.RunnerList, error) {
	r.lists.Add(1)
	if r.waitForRunners != nil {
		select {
		case <-r.waitForRunners:
		case <-ctx.Done():
			r.canceled.Store(true)
			return nil, ctx.Err()
		}
	}
	runner := ebsv1.Runner{
		ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "node-uid"},
		Spec:       ebsv1.RunnerSpec{Type: "ct"},
		Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline, Allocatable: map[string]string{"cpu": "1", "memory": "1Gi"}},
	}
	return &ebsv1.RunnerList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []ebsv1.Runner{runner}}, nil
}
