package statement

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	ebsv1 "ebs-api/ebs/v1"
	"scheduler/pkg/cache"
	"scheduler/pkg/client"
	"scheduler/pkg/framework"
)

type fakeCache struct {
	assumes int
	forgets int
}

func (f *fakeCache) Snapshot(string, types.UID) (*framework.Snapshot, error) { return nil, nil }

func (f *fakeCache) Assume(cache.AssumeRequest) (uint64, error) {
	f.assumes++
	return 7, nil
}

func (f *fakeCache) Forget(string, types.UID, uint64) bool {
	f.forgets++
	return true
}

func (f *fakeCache) GetAssumed(string, types.UID) (*cache.AssumedJob, bool) { return nil, false }

func (f *fakeCache) ClaimExpiredAssumed(time.Time, time.Duration, int) []*cache.AssumedJob {
	return nil
}

type fakeJobs struct {
	afterGet  context.CancelFunc
	current   *ebsv1.Job
	response  *ebsv1.Job
	updateErr error
	gets      int
	updates   int
}

func (f *fakeJobs) List(context.Context, metav1.ListOptions) (*ebsv1.JobList, error) { return nil, nil }

func (f *fakeJobs) Watch(context.Context, metav1.ListOptions) (watch.Interface, error) {
	return nil, nil
}

func (f *fakeJobs) Get(context.Context, string, string, metav1.GetOptions) (*ebsv1.Job, error) {
	f.gets++
	if f.afterGet != nil {
		f.afterGet()
	}
	return f.current.DeepCopy(), nil
}

func (f *fakeJobs) UpdateStatus(context.Context, string, string, *ebsv1.Job, metav1.UpdateOptions) (*ebsv1.Job, error) {
	f.updates++
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	if f.response == nil {
		return nil, nil
	}
	return f.response.DeepCopy(), nil
}

func pending() *ebsv1.Job {
	return &ebsv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "p", Name: "j", UID: "u", ResourceVersion: "1"},
		Status:     ebsv1.JobStatus{Phase: ebsv1.JobPending},
	}
}

func request() Request {
	return Request{
		JobKey:             "p/j",
		JobUID:             "u",
		RunnerName:         "r",
		RunnerUID:          "ru",
		RunnerRevision:     1,
		JobResourceVersion: "1",
	}
}

func TestCanceledCycleDoesNotBind(t *testing.T) {
	for _, phase := range []string{"before Assume", "after GET"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fc := &fakeCache{}
			jobs := &fakeJobs{current: pending()}
			want := 0
			if phase == "before Assume" {
				cancel()
			} else {
				jobs.afterGet = cancel
				want = 1
			}
			st, err := New(fc, jobs, request())
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Commit(ctx); !errors.Is(err, context.Canceled) || st.State() != StateDiscarded {
				t.Fatalf("canceled cycle: state=%s err=%v", st.State(), err)
			}
			if fc.assumes != want || fc.forgets != want || jobs.gets != want || jobs.updates != 0 {
				t.Fatalf("unexpected operations: cache=%+v jobs=%+v", fc, jobs)
			}
		})
	}
}

func TestUnknownWriteRetainsAssumptionAndIsIdempotent(t *testing.T) {
	fc := &fakeCache{}
	jobs := &fakeJobs{
		current:   pending(),
		updateErr: &client.WriteError{Outcome: client.WriteUnknown, Err: errors.New("timeout")},
	}
	s, err := New(fc, jobs, request())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Commit(context.Background()); !errors.Is(err, ErrBindOutcomeUnknown) {
		t.Fatalf("err=%v", err)
	}
	s.Discard()
	_ = s.Commit(context.Background())
	if fc.assumes != 1 || fc.forgets != 0 || jobs.updates != 1 {
		t.Fatalf("assumes=%d forgets=%d updates=%d", fc.assumes, fc.forgets, jobs.updates)
	}
}

func TestUnexpectedSuccessResponseIsUnknown(t *testing.T) {
	fc := &fakeCache{}
	jobs := &fakeJobs{current: pending(), response: pending()}
	s, _ := New(fc, jobs, request())
	if err := s.Commit(context.Background()); !errors.Is(err, ErrBindOutcomeUnknown) {
		t.Fatalf("err=%v", err)
	}
	if fc.forgets != 0 {
		t.Fatal("unknown outcome must retain assumption")
	}
}

func TestPreBindVersionChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		uid    types.UID
		phase  ebsv1.JobPhase
		runner string
		want   error
	}{
		{"still eligible", "u", ebsv1.JobPending, "", ErrConflictRetryable},
		{"replaced", "other", ebsv1.JobPending, "", ErrJobNoLongerSchedulable},
		{"aborted", "u", ebsv1.JobAborted, "", ErrJobNoLongerSchedulable},
		{"assigned", "u", ebsv1.JobPending, "other", ErrJobNoLongerSchedulable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := pending()
			job.ResourceVersion = "2"
			job.UID, job.Status.Phase, job.Status.Runner = tc.uid, tc.phase, tc.runner
			fc := &fakeCache{}
			jobs := &fakeJobs{current: job}
			s, err := New(fc, jobs, request())
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Commit(t.Context()); !errors.Is(err, tc.want) || s.State() != StateDiscarded {
				t.Fatalf("state=%s err=%v, want Discarded and %v", s.State(), err, tc.want)
			}
			s.Discard()
			if fc.assumes != 1 || fc.forgets != 1 || jobs.gets != 1 || jobs.updates != 0 {
				t.Fatalf("unexpected operations: cache=%+v jobs=%+v", fc, jobs)
			}
		})
	}
}

func TestConflictIsRechecked(t *testing.T) {
	fc := &fakeCache{}
	jobs := &fakeJobs{
		current: pending(),
		updateErr: &client.WriteError{
			Outcome: client.WriteRejected,
			Err: apierrors.NewConflict(
				schema.GroupResource{Group: "ebs", Resource: "jobs"}, "j", errors.New("conflict"),
			),
		},
	}
	s, _ := New(fc, jobs, request())
	if err := s.Commit(context.Background()); !errors.Is(err, ErrConflictRetryable) {
		t.Fatalf("err=%v", err)
	}
	if fc.forgets != 1 || jobs.gets != 2 {
		t.Fatalf("forgets=%d gets=%d", fc.forgets, jobs.gets)
	}
}
