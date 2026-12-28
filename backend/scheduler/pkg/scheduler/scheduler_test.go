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
