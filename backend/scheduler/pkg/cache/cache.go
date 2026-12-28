package cache

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	ebsv1 "ebs-api/ebs/v1"
	"scheduler/pkg/framework"
)

var ErrStaleSnapshot = errors.New("stale scheduler snapshot")

type Interface interface {
	Assume(AssumeRequest) (uint64, error)
	Forget(jobKey string, uid types.UID, generation uint64) bool
}

type AssumeRequest struct {
	JobKey             string
	JobUID             types.UID
	RunnerName         string
	RunnerUID          types.UID
	RunnerRevision     uint64
	Requests           framework.Resource
	JobResourceVersion string
}

type AssumedJob struct {
	AssumeRequest
	Generation  uint64
	NextCheckAt time.Time
}

type assumedUsage struct {
	requests framework.Resource
	count    int64
}

type jobState struct {
	framework.JobSnapshot
	phase    ebsv1.JobPhase
	runner   string
	requests framework.Resource
	invalid  error
}

type runnerState struct {
	uid         types.UID
	labels      map[string]string
	spec        ebsv1.RunnerSpec
	phase       ebsv1.RunnerPhase
	allocatable framework.Resource
	invalid     error
	revision    uint64
}

type SchedulerCache struct {
	mu sync.RWMutex

	jobs            map[string]*jobState
	runners         map[string]*runnerState
	runningUsage    map[string]framework.Resource
	runningJobCount map[string]int64
	runningInvalid  map[string]int64
	assumedByJob    map[string]*AssumedJob
	assumedByRunner map[string]assumedUsage
	nextGeneration  uint64
	now             func() time.Time
	assumeTimeout   time.Duration
}

func New(assumeTimeout ...time.Duration) *SchedulerCache {
	timeout := 30 * time.Second
	if len(assumeTimeout) > 0 {
		timeout = assumeTimeout[0]
	}
	return &SchedulerCache{
		jobs:            map[string]*jobState{},
		runners:         map[string]*runnerState{},
		runningUsage:    map[string]framework.Resource{},
		runningJobCount: map[string]int64{},
		runningInvalid:  map[string]int64{},
		assumedByJob:    map[string]*AssumedJob{},
		assumedByRunner: map[string]assumedUsage{},
		now:             time.Now,
		assumeTimeout:   timeout,
	}
}

func JobKey(job *ebsv1.Job) string { return job.Namespace + "/" + job.Name }

func (j *jobState) schedulable() bool {
	return j.phase == ebsv1.JobPending && j.runner == ""
}

func (j *jobState) running() bool {
	return j.phase == ebsv1.JobRunning && j.runner != ""
}

// RefreshJobVersion reuses unchanged scheduling inputs only if the cache matches the previous event.
func (c *SchedulerCache) RefreshJobVersion(old *ebsv1.Job, version string) bool {
	key := JobKey(old)
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.jobs[key]
	if state == nil || state.UID != old.UID || state.ResourceVersion != old.ResourceVersion {
		return false
	}
	if state.ResourceVersion != version {
		state.ResourceVersion = version
	}
	return true
}

func (c *SchedulerCache) UpsertJob(job *ebsv1.Job) {
	if job == nil {
		return
	}
	key := JobKey(job)
	next := &jobState{
		JobSnapshot: framework.JobSnapshot{Key: key, UID: job.UID, ResourceVersion: job.ResourceVersion},
		phase:       job.Status.Phase,
		runner:      job.Status.Runner,
	}
	if next.schedulable() {
		next.Runtime = job.Spec.Runtime
		next.NodeSelector = maps.Clone(job.Spec.NodeSelector)
		next.Tolerations = slices.Clone(job.Spec.Tolerations)
	}
	next.requests, next.invalid = framework.ParseRequests(job.Spec.Resources)
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.jobs[key]
	changed := old == nil || old.UID != next.UID || old.phase != next.phase ||
		old.runner != next.runner || !old.requests.Equal(next.requests) || !sameError(old.invalid, next.invalid)
	if old != nil && changed {
		c.removeRunningLocked(old)
	}
	c.jobs[key] = next
	if changed {
		// Transfer occupancy to Running before releasing the assumption under the same lock.
		c.addRunningLocked(next)
	}
	if assumed := c.assumedByJob[key]; assumed != nil && (assumed.JobUID != next.UID || !next.schedulable()) {
		c.forgetLocked(assumed)
	}
}

// DeleteJob reports whether the removed Job was Running, even if the event carries a terminal phase.
func (c *SchedulerCache) DeleteJob(key string, uid types.UID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.jobs[key]
	if old == nil || old.UID != uid {
		return false
	}
	c.removeRunningLocked(old)
	delete(c.jobs, key)
	if assumed := c.assumedByJob[key]; assumed != nil && assumed.JobUID == uid {
		c.forgetLocked(assumed)
	}
	return old.phase == ebsv1.JobRunning
}

func (c *SchedulerCache) addRunningLocked(state *jobState) {
	if !state.running() {
		return
	}
	name := state.runner
	c.runningUsage[name] = c.runningUsage[name].Add(state.requests)
	c.runningJobCount[name]++
	if state.invalid != nil {
		c.runningInvalid[name]++
	}
	if runner := c.runners[name]; runner != nil {
		runner.revision++
	}
}

func (c *SchedulerCache) removeRunningLocked(state *jobState) {
	if !state.running() {
		return
	}
	name := state.runner
	c.runningUsage[name] = c.runningUsage[name].Sub(state.requests)
	c.runningJobCount[name]--
	if state.invalid != nil {
		c.runningInvalid[name]--
	}
	if c.runningJobCount[name] <= 0 {
		delete(c.runningJobCount, name)
		delete(c.runningUsage, name)
	}
	if c.runningInvalid[name] <= 0 {
		delete(c.runningInvalid, name)
	}
	if runner := c.runners[name]; runner != nil {
		runner.revision++
	}
}

func (c *SchedulerCache) HasRunner(name string, uid types.UID) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	runner := c.runners[name]
	return runner != nil && runner.uid == uid
}

func (c *SchedulerCache) UpsertRunner(runner *ebsv1.Runner) {
	if runner == nil {
		return
	}
	next := &runnerState{
		uid:      runner.UID,
		labels:   maps.Clone(runner.Labels),
		spec:     *runner.Spec.DeepCopy(),
		phase:    runner.Status.Phase,
		revision: 1,
	}
	next.allocatable, next.invalid = framework.ParseAllocatable(runner.Status.Allocatable)
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.runners[runner.Name]; old != nil {
		next.revision = old.revision
		if old.uid != next.uid || old.phase != next.phase || !reflect.DeepEqual(old.labels, next.labels) ||
			!reflect.DeepEqual(old.spec, next.spec) || !old.allocatable.Equal(next.allocatable) || !sameError(old.invalid, next.invalid) {
			next.revision++
		}
	}
	c.runners[runner.Name] = next
}

func sameError(a, b error) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func (c *SchedulerCache) DeleteRunner(name string, uid types.UID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.runners[name]; old != nil && old.uid == uid {
		delete(c.runners, name)
	}
}

func (c *SchedulerCache) Snapshot(jobKey string, uid types.UID) (*framework.Snapshot, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	job := c.jobs[jobKey]
	if job == nil || job.UID != uid || !job.schedulable() {
		return nil, ErrStaleSnapshot
	}
	result := &framework.Snapshot{
		Job:      job.JobSnapshot,
		Requests: job.requests.DeepCopy(),
		Invalid:  job.invalid,
		Runners:  make(map[string]*framework.RunnerSnapshot, len(c.runners)),
	}
	result.Job.NodeSelector = maps.Clone(job.NodeSelector)
	result.Job.Tolerations = slices.Clone(job.Tolerations)
	for name, runner := range c.runners {
		assumed := c.assumedByRunner[name]
		available := runner.allocatable.Sub(c.runningUsage[name]).Sub(assumed.requests).ClampZero()
		invalid := runner.invalid
		if invalid == nil && c.runningInvalid[name] > 0 {
			invalid = fmt.Errorf("runner has Running Job with invalid resource requests")
		}
		result.Runners[name] = &framework.RunnerSnapshot{
			UID:             runner.uid,
			Labels:          maps.Clone(runner.labels),
			Spec:            *runner.spec.DeepCopy(),
			Phase:           runner.phase,
			Allocatable:     runner.allocatable.DeepCopy(),
			Available:       available,
			RunningJobCount: c.runningJobCount[name],
			AssumedJobCount: assumed.count,
			Revision:        runner.revision,
			Invalid:         invalid,
		}
	}
	return result, nil
}

func (c *SchedulerCache) Assume(request AssumeRequest) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	job := c.jobs[request.JobKey]
	runner := c.runners[request.RunnerName]
	if job == nil || job.UID != request.JobUID || job.ResourceVersion != request.JobResourceVersion ||
		!job.schedulable() || runner == nil || runner.uid != request.RunnerUID ||
		runner.revision != request.RunnerRevision || runner.invalid != nil {
		return 0, ErrStaleSnapshot
	}
	if old := c.assumedByJob[request.JobKey]; old != nil {
		if old.JobUID == request.JobUID && old.RunnerUID == request.RunnerUID &&
			old.RunnerRevision == request.RunnerRevision && old.JobResourceVersion == request.JobResourceVersion &&
			old.Requests.Equal(request.Requests) {
			return old.Generation, nil
		}
		return 0, ErrStaleSnapshot
	}
	usage := c.assumedByRunner[request.RunnerName]
	used := c.runningUsage[request.RunnerName].Add(usage.requests)
	if !runner.allocatable.Sub(used).Fits(request.Requests) {
		return 0, ErrStaleSnapshot
	}
	c.nextGeneration++
	request.Requests = request.Requests.DeepCopy()
	assumed := &AssumedJob{
		AssumeRequest: request,
		Generation:    c.nextGeneration,
		NextCheckAt:   c.now().Add(c.assumeTimeout),
	}
	c.assumedByJob[request.JobKey] = assumed
	usage.requests = usage.requests.Add(request.Requests)
	usage.count++
	c.assumedByRunner[request.RunnerName] = usage
	return assumed.Generation, nil
}

func (c *SchedulerCache) Forget(key string, uid types.UID, generation uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.assumedByJob[key]
	if a == nil || a.JobUID != uid || a.Generation != generation {
		return false
	}
	c.forgetLocked(a)
	return true
}

func (c *SchedulerCache) forgetLocked(a *AssumedJob) {
	delete(c.assumedByJob, a.JobKey)
	usage := c.assumedByRunner[a.RunnerName]
	usage.count--
	if usage.count == 0 {
		delete(c.assumedByRunner, a.RunnerName)
		return
	}
	usage.requests = usage.requests.Sub(a.Requests)
	c.assumedByRunner[a.RunnerName] = usage
}

func (c *SchedulerCache) ClaimExpiredAssumed(now time.Time, retryAfter time.Duration, limit int) []*AssumedJob {
	if limit <= 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var keys []string
	for key, a := range c.assumedByJob {
		if a.NextCheckAt.IsZero() || !a.NextCheckAt.After(now) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	keys = keys[:min(limit, len(keys))]
	result := make([]*AssumedJob, 0, len(keys))
	for _, key := range keys {
		a := c.assumedByJob[key]
		a.NextCheckAt = now.Add(retryAfter)
		record := *a
		record.Requests = a.Requests.DeepCopy()
		result = append(result, &record)
	}
	return result
}

func (c *SchedulerCache) AssumedCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.assumedByJob)
}
