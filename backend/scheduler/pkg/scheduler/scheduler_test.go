package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	ebsv1 "ebs-api/ebs/v1"
	"scheduler/pkg/action/allocate"
	"scheduler/pkg/cache"
	"scheduler/pkg/client"
	"scheduler/pkg/framework"
	"scheduler/pkg/queue"
)

type bindingJobs struct {
	client.JobInterface
	current *ebsv1.Job
	writes  []*ebsv1.Job
}

func (j *bindingJobs) Get(context.Context, string, string, metav1.GetOptions) (*ebsv1.Job, error) {
	return j.current.DeepCopy(), nil
}

func (j *bindingJobs) UpdateStatus(_ context.Context, _, _ string, job *ebsv1.Job, _ metav1.UpdateOptions) (*ebsv1.Job, error) {
	j.writes = append(j.writes, job)
	return job.DeepCopy(), nil
}

func TestWorkerSelectsHighestScoreThenSmallestRunnerName(t *testing.T) {
	for _, order := range [][]string{{"a", "b", "c", "d"}, {"d", "c", "b", "a"}} {
		synctest.Test(t, func(t *testing.T) {
			job := &ebsv1.Job{
				ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: "j", UID: "u", ResourceVersion: "1"},
				Spec: ebsv1.JobSpec{
					NodeSelector: map[string]string{"arch": "aarch64", "pool": "build"},
					Resources:    ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "1"}},
				},
				Status: ebsv1.JobStatus{Phase: ebsv1.JobPending},
			}
			jobs := &bindingJobs{current: job}
			s := &Scheduler{cache: cache.New(), queue: queue.New(time.Second, time.Second), metrics: newMetrics()}
			s.action = allocate.New(s.cache, jobs)
			defer s.queue.ShutDown()
			// a scores lower, b and c tie, and d has more capacity but fails the selector.
			cpu := map[string]string{"a": "1", "b": "4", "c": "4", "d": "8"}
			for _, name := range order {
				labels := map[string]string{"arch": "aarch64", "pool": "build"}
				if name == "d" {
					labels["pool"] = "other"
				}
				s.onRunnerAdd(&ebsv1.Runner{
					ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: labels},
					Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline, Allocatable: map[string]string{"cpu": cpu[name]}},
				})
			}
			s.onJobAdd(job)
			go func() {
				if err := s.worker(t.Context()); err != nil {
					t.Errorf("worker: %v", err)
				}
			}()
			synctest.Wait()
			if len(jobs.writes) != 1 || jobs.writes[0].Status.Runner != "b" {
				t.Fatalf("order %v: expected one binding to b, got %+v", order, jobs.writes)
			}
		})
	}
}

func TestWorkerRetriesAfterMetadataOnlyUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		job := &ebsv1.Job{
			ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: "j", UID: "u", ResourceVersion: "1"},
			Spec:       ebsv1.JobSpec{Payload: `{"package_name":"demo"}`},
			Status:     ebsv1.JobStatus{Phase: ebsv1.JobPending},
		}
		latest := job.DeepCopy()
		latest.ResourceVersion = "2"
		latest.Annotations = map[string]string{"note": "updated"}
		jobs := &bindingJobs{current: latest}
		s := &Scheduler{cache: cache.New(), queue: queue.New(time.Second, time.Second), metrics: newMetrics()}
		s.action = allocate.New(s.cache, jobs)
		defer s.queue.ShutDown()
		s.onRunnerAdd(&ebsv1.Runner{
			ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "runner"},
			Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline, Allocatable: map[string]string{"cpu": "1", "memory": "1Gi"}},
		})
		s.onJobAdd(job)
		go func() {
			if err := s.worker(t.Context()); err != nil {
				t.Errorf("worker: %v", err)
			}
		}()
		synctest.Wait()
		if _, backoff, _ := s.queue.Depths(); backoff != 1 || len(jobs.writes) != 0 {
			t.Fatalf("stale decision: backoff=%d writes=%d", backoff, len(jobs.writes))
		}

		// This event refreshes the cache but does not enqueue the Job.
		s.onJobUpdate(job, latest)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(jobs.writes) != 1 {
			t.Fatalf("got %d binds, want one", len(jobs.writes))
		}
		bound := jobs.writes[0]
		if bound.Spec.Payload != latest.Spec.Payload || bound.Annotations["note"] != "updated" {
			t.Fatal("binding did not preserve fields outside the scheduling snapshot")
		}
		if bound.ResourceVersion != latest.ResourceVersion || bound.Status.Phase != ebsv1.JobRunning || bound.Status.Runner != "node" {
			t.Fatalf("unexpected binding: version=%s status=%+v", bound.ResourceVersion, bound.Status)
		}
	})
}

func TestRunnerUpdateCacheAndActivation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*ebsv1.Runner)
		activate bool
		revision uint64
	}{
		{"resync", func(*ebsv1.Runner) {}, false, 1},
		{"heartbeat", func(r *ebsv1.Runner) {
			r.ResourceVersion = "2"
			r.Status.Heartbeat = metav1.Now()
			r.Status.ActiveJobs = 3
			r.Status.Capacity = map[string]string{"cpu": "8"}
			r.Status.Addresses = []ebsv1.RunnerAddress{{Address: "node"}}
		}, false, 1},
		{"replacement", func(r *ebsv1.Runner) { r.UID = "replacement" }, true, 2},
		{"phase", func(r *ebsv1.Runner) { r.Status.Phase = ebsv1.RunnerOffline }, true, 2},
		{"labels", func(r *ebsv1.Runner) { r.Labels = map[string]string{"pool": "new"} }, true, 2},
		{"absent to empty labels", func(r *ebsv1.Runner) { r.Labels = map[string]string{} }, true, 2},
		{"taints", func(r *ebsv1.Runner) { r.Spec.Taints = []ebsv1.RunnerTaint{{Key: "pool"}} }, true, 2},
		{"allocatable", func(r *ebsv1.Runner) { r.Status.Allocatable["cpu"] = "2" }, true, 2},
		{"equivalent quantity", func(r *ebsv1.Runner) { r.Status.Allocatable["cpu"] = "1000m" }, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Scheduler{cache: cache.New(), queue: queue.New(time.Hour, time.Hour)}
			defer s.queue.ShutDown()
			runner := &ebsv1.Runner{
				ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "original"},
				Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline, Allocatable: map[string]string{"cpu": "1"}},
			}
			s.onRunnerAdd(runner)
			s.onJobAdd(&ebsv1.Job{
				ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: "j", UID: "job"},
				Status:     ebsv1.JobStatus{Phase: ebsv1.JobPending},
			})
			item, _ := s.queue.Pop()
			s.queue.AddBackoff(item, nil)
			next := runner.DeepCopy()
			tc.change(next)
			s.onRunnerUpdate(runner, next)
			active, backoff, _ := s.queue.Depths()
			if (active == 1) != tc.activate || active+backoff != 1 {
				t.Fatalf("active=%d backoff=%d, want activation=%t", active, backoff, tc.activate)
			}
			snap, err := s.cache.Snapshot(item.Key, item.UID)
			if err != nil {
				t.Fatal(err)
			}
			got := snap.Runners[runner.Name]
			if got == nil || got.UID != next.UID || got.Revision != tc.revision {
				t.Fatalf("unexpected Runner snapshot: %+v", got)
			}
		})
	}
}

func TestRunnerResyncRepairsCacheAndInvalidCapacity(t *testing.T) {
	s := &Scheduler{cache: cache.New(), queue: queue.New(time.Hour, time.Hour)}
	defer s.queue.ShutDown()
	s.cache.UpsertJob(&ebsv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: "j", UID: "job"},
		Status:     ebsv1.JobStatus{Phase: ebsv1.JobPending},
	})
	snapshot := func() *framework.RunnerSnapshot {
		t.Helper()
		snap, err := s.cache.Snapshot("p/j", "job")
		if err != nil || snap.Runners["node"] == nil {
			t.Fatalf("missing Runner after update: snapshot=%+v err=%v", snap, err)
		}
		return snap.Runners["node"]
	}
	runner := &ebsv1.Runner{
		ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "original"},
		Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline, Allocatable: map[string]string{"cpu": "invalid"}},
	}
	s.onRunnerUpdate(runner, runner)
	if snapshot().Invalid == nil {
		t.Fatal("resync did not restore the invalid Runner")
	}
	replacement := runner.DeepCopy()
	replacement.UID = "replacement"
	s.onRunnerUpdate(replacement, replacement)
	if got := snapshot(); got.UID != replacement.UID || got.Invalid == nil {
		t.Fatalf("resync kept the stale Runner: %+v", got)
	}
	fixed := replacement.DeepCopy()
	fixed.Status.Allocatable["cpu"] = "2"
	s.onRunnerUpdate(replacement, fixed)
	if got := snapshot(); got.Invalid != nil || got.Allocatable.CPU.Value() != 2 {
		t.Fatalf("capacity did not recover: %+v", got)
	}
}

func BenchmarkRunnerHeartbeat(b *testing.B) {
	s := &Scheduler{cache: cache.New(), queue: queue.New(time.Second, time.Second)}
	defer s.queue.ShutDown()
	runner := &ebsv1.Runner{
		ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "runner", Labels: map[string]string{"arch": "aarch64", "pool": "build"}},
		Spec:       ebsv1.RunnerSpec{Type: ebsv1.ExecutionTypeContainer, Taints: []ebsv1.RunnerTaint{{Key: "pool"}}},
		Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline, Allocatable: map[string]string{"cpu": "64", "memory": "128Gi"}},
	}
	s.onRunnerAdd(runner)
	next := runner.DeepCopy()
	next.Status.Heartbeat = metav1.Now()
	b.ReportAllocs()
	for b.Loop() {
		s.onRunnerUpdate(runner, next)
	}
}

func TestScheduleInvalidJobInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		spec   ebsv1.JobSpec
		reason string
	}{
		{"negative CPU", ebsv1.JobSpec{Resources: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "-1"}}}, "invalid-job-resources"},
		{"invalid operator", ebsv1.JobSpec{Tolerations: []ebsv1.Toleration{{Operator: "bad"}}}, "runner-or-plugin-error"},
		{"invalid effect", ebsv1.JobSpec{Tolerations: []ebsv1.Toleration{{Effect: "bad"}}}, "runner-or-plugin-error"},
		{"selector rejects before taint filter", ebsv1.JobSpec{
			NodeSelector: map[string]string{"pool": "other"},
			Tolerations:  []ebsv1.Toleration{{Operator: "bad"}},
		}, "no-fit-runner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &ebsv1.Job{
				ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: "j", UID: "u", ResourceVersion: "1"},
				Spec:       tc.spec,
				Status:     ebsv1.JobStatus{Phase: ebsv1.JobPending},
			}
			jobs := &bindingJobs{current: job}
			s := &Scheduler{cache: cache.New()}
			s.action = allocate.New(s.cache, jobs)
			s.cache.UpsertRunner(&ebsv1.Runner{
				ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "runner"},
				Status:     ebsv1.RunnerStatus{Phase: ebsv1.RunnerOnline},
			})
			s.cache.UpsertJob(job)
			item := &queue.QueuedJob{Key: cache.JobKey(job), UID: job.UID}
			result := s.schedule(t.Context(), item)
			code, action := framework.ResultUnschedulable, framework.QueueAddBackoff
			if tc.reason == "invalid-job-resources" {
				code, action = framework.UnschedulableError, framework.QueueDone
			}
			if result.Code != code || result.QueueAction != action || result.Reason != tc.reason || len(jobs.writes) != 0 {
				t.Fatalf("result=%+v writes=%d", result, len(jobs.writes))
			}
			job.ResourceVersion = "2"
			job.Spec = ebsv1.JobSpec{}
			s.cache.UpsertJob(job)
			if result := s.schedule(t.Context(), item); result.Code != framework.Scheduled || len(jobs.writes) != 1 {
				t.Fatalf("corrected Job: result=%+v writes=%d", result, len(jobs.writes))
			}
		})
	}
}
