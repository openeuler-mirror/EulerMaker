package cache

import (
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	ebsv1 "ebs-api/ebs/v1"
	"scheduler/pkg/framework"
)

func testJob(name string, uid types.UID) *ebsv1.Job {
	return &ebsv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: name, UID: uid, ResourceVersion: "1"},
		Spec: ebsv1.JobSpec{
			Resources: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "1", "memory": "1Gi"}},
		},
		Status: ebsv1.JobStatus{Phase: ebsv1.JobPending},
	}
}

func testRunner() *ebsv1.Runner {
	return &ebsv1.Runner{
		ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "runner"},
		Spec:       ebsv1.RunnerSpec{Type: "ct"},
		Status: ebsv1.RunnerStatus{
			Phase:       "Online",
			Allocatable: map[string]string{"cpu": "1", "memory": "1Gi"},
		},
	}
}

func TestSnapshotIsolationAndRunnerRevision(t *testing.T) {
	c := New()
	job, runner := testJob("a", "a"), testRunner()
	job.Spec.Runtime = ebsv1.ExecutionTypeVM
	job.Spec.NodeSelector = map[string]string{"pool": "build"}
	job.Spec.Tolerations = []ebsv1.Toleration{{Key: "pool"}}
	runner.Labels = map[string]string{"pool": "build"}
	runner.Spec.Taints = []ebsv1.RunnerTaint{{Key: "pool"}}
	c.UpsertJob(job)
	c.UpsertRunner(runner)
	job.Spec.NodeSelector["pool"], job.Spec.Tolerations[0].Key = "other", "other"
	runner.Labels["pool"], runner.Spec.Taints[0].Key = "other", "other"
	for range 2 {
		snap, err := c.Snapshot("p/a", "a")
		if err != nil {
			t.Fatal(err)
		}
		j, r := snap.Job, snap.Runners["r"]
		if j.Key != "p/a" || j.Runtime != ebsv1.ExecutionTypeVM || j.NodeSelector["pool"] != "build" ||
			j.Tolerations[0].Key != "pool" || r.Labels["pool"] != "build" || r.Spec.Taints[0].Key != "pool" {
			t.Fatalf("scheduling fields changed: job=%+v runner=%+v", j, r)
		}
		j.NodeSelector["pool"], j.Tolerations[0].Key = "changed", "changed"
		r.Labels["pool"], r.Spec.Taints[0].Key = "changed", "changed"
	}
	runner.Labels["pool"], runner.Spec.Taints[0].Key = "build", "pool"
	runner.Status.Heartbeat = metav1.Now()
	c.UpsertRunner(runner)
	if c.runners["r"].revision != 1 {
		t.Fatal("heartbeat invalidated the scheduling snapshot")
	}
	runner.Spec.Unschedulable = true
	c.UpsertRunner(runner)
	if c.runners["r"].revision != 2 {
		t.Fatal("spec change did not invalidate the scheduling snapshot")
	}
}

func TestAssumeIsAtomic(t *testing.T) {
	c := New(time.Minute)
	j1, j2 := testJob("a", "a"), testJob("b", "b")
	c.UpsertJob(j1)
	c.UpsertJob(j2)
	c.UpsertRunner(testRunner())
	snap, err := c.Snapshot("p/a", "a")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, j := range []*ebsv1.Job{j1, j2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Assume(AssumeRequest{
				JobKey:             JobKey(j),
				JobUID:             j.UID,
				RunnerName:         "r",
				RunnerUID:          "runner",
				RunnerRevision:     snap.Runners["r"].Revision,
				Requests:           snap.Requests,
				JobResourceVersion: "1",
			})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("got %d successful assumptions, want 1", success)
	}
}

func assumeJob(t *testing.T, c *SchedulerCache, job *ebsv1.Job) uint64 {
	t.Helper()
	snap, err := c.Snapshot(JobKey(job), job.UID)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := c.Assume(AssumeRequest{
		JobKey:             snap.Job.Key,
		JobUID:             job.UID,
		JobResourceVersion: snap.Job.ResourceVersion,
		RunnerName:         "r",
		RunnerUID:          snap.Runners["r"].UID,
		RunnerRevision:     snap.Runners["r"].Revision,
		Requests:           snap.Requests,
	})
	if err != nil {
		t.Fatal(err)
	}
	return gen
}

func TestClaimExpiredAfterRunnerRecreation(t *testing.T) {
	c := New(time.Minute)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	runner := testRunner()
	runner.Status.Allocatable = map[string]string{"cpu": "2", "memory": "2Gi"}
	c.UpsertRunner(runner)
	for _, name := range []string{"b", "a"} {
		job := testJob(name, types.UID(name))
		c.UpsertJob(job)
		assumeJob(t, c, job)
	}
	c.DeleteRunner("r", runner.UID)
	runner.UID = "replacement"
	c.UpsertRunner(runner)
	snap, err := c.Snapshot("p/a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if r := snap.Runners["r"]; r.UID != runner.UID || r.AssumedJobCount != 2 || !r.Available.Equal(framework.Resource{}) {
		t.Fatalf("lost pending reservations on Runner recreation: %+v", r)
	}
	if got := c.ClaimExpiredAssumed(now, time.Minute, 2); len(got) != 0 {
		t.Fatal("claimed unexpired assumptions")
	}
	now = now.Add(time.Minute)
	for _, key := range []string{"p/a", "p/b"} {
		batch := c.ClaimExpiredAssumed(now, time.Minute, 1)
		if len(batch) != 1 || batch[0].JobKey != key || batch[0].RunnerUID != "runner" || !batch[0].NextCheckAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("claim %s: %+v", key, batch)
		}
		batch[0].NextCheckAt = now
	}
	if got := c.ClaimExpiredAssumed(now, time.Minute, 2); len(got) != 0 {
		t.Fatal("confirmation copy mutated the cache")
	}
}

func TestAssumedUsageAndRecovery(t *testing.T) {
	c := New()
	runner := testRunner()
	runner.Status.Allocatable = map[string]string{"cpu": "4", "memory": "4Gi"}
	c.UpsertRunner(runner)
	a, b := testJob("a", "a"), testJob("b", "b")
	b.Spec.Resources.Requests["cpu"] = "2"
	c.UpsertJob(a)
	c.UpsertJob(b)
	c.UpsertJob(testJob("probe", "probe"))
	check := func(assumed, running int64, cpu, memory string) {
		t.Helper()
		snap, err := c.Snapshot("p/probe", "probe")
		if err != nil {
			t.Fatal(err)
		}
		r := snap.Runners["r"]
		want, err := framework.ParseAllocatable(map[string]string{"cpu": cpu, "memory": memory})
		if err != nil || !r.Available.Equal(want) || r.AssumedJobCount != assumed ||
			r.RunningJobCount != running || c.AssumedCount() != int(assumed) {
			t.Fatalf("snapshot=%+v, want assumed=%d running=%d available=%s/%s", r, assumed, running, cpu, memory)
		}
	}
	assumeJob(t, c, b)
	first := assumeJob(t, c, a)
	if assumeJob(t, c, a) != first {
		t.Fatal("idempotent Assume changed generation")
	}
	check(2, 0, "1", "2Gi")
	if !c.Forget("p/a", "a", first) {
		t.Fatal("failed to release current assumption")
	}
	check(1, 0, "2", "3Gi")
	assumeJob(t, c, a)
	if c.Forget("p/a", "a", first) {
		t.Fatal("late confirmation released a newer assumption")
	}
	check(2, 0, "1", "2Gi")
	b.Status.Phase, b.Status.Runner = ebsv1.JobRunning, "r"
	c.UpsertJob(b)
	c.UpsertJob(b)
	check(1, 1, "1", "2Gi")
	replacement := testJob("a", "replacement")
	c.UpsertJob(replacement)
	check(0, 1, "2", "3Gi")
	assumeJob(t, c, replacement)
	c.DeleteJob("p/a", "a")
	check(1, 1, "1", "2Gi")
	c.DeleteJob("p/a", "replacement")
	c.DeleteJob("p/b", "b")
	check(0, 0, "4", "4Gi")
	if len(c.assumedByRunner) != 0 {
		t.Fatal("empty runner usage retained")
	}
}

func TestRefreshJobVersion(t *testing.T) {
	c := New()
	job := testJob("j", "uid")
	if c.RefreshJobVersion(job, "2") {
		t.Fatal("missing entry must be rebuilt")
	}
	c.UpsertRunner(testRunner())
	c.UpsertJob(job)
	gen := assumeJob(t, c, job)
	state := c.jobs["p/j"]
	if !c.RefreshJobVersion(job, "2") || state != c.jobs["p/j"] || state.ResourceVersion != "2" {
		t.Fatal("version refresh did not reuse the cached Job")
	}
	replacement := testJob("j", "other")
	replacement.ResourceVersion = "2"
	if c.RefreshJobVersion(job, "3") || c.RefreshJobVersion(replacement, "3") {
		t.Fatal("unexpected cache hit for a stale version or UID")
	}
	if state.ResourceVersion != "2" || !c.Forget("p/j", "uid", gen) {
		t.Fatal("version refresh changed the assumption or accepted a stale version")
	}
}

func TestResyncDoesNotDoubleCountRunningJob(t *testing.T) {
	c := New()
	r := testRunner()
	r.Status.Allocatable["cpu"] = "2"
	c.UpsertRunner(r)
	j := testJob("a", "a")
	j.Status.Phase = ebsv1.JobRunning
	j.Status.Runner = "r"
	c.UpsertJob(j)
	c.UpsertJob(j.DeepCopy())
	pending := testJob("b", "b")
	c.UpsertJob(pending)
	snap, err := c.Snapshot("p/b", "b")
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Runners["r"].RunningJobCount; got != 1 {
		t.Fatalf("running count=%d", got)
	}
}
