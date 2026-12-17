package job

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/source"
	ebsv1 "ebs-api/ebs/v1"
)

func TestProjectRetention(t *testing.T) {
	const day = 24 * time.Hour
	end := time.Unix(10_000_000, 0)
	for _, tc := range []struct {
		name, period, global string
		age                  time.Duration
		want                 string
	}{
		{"before hourly deadline", "12h", "archive", 12*time.Hour - time.Second, ""},
		{"hourly deadline", "12h", "archive", 12 * time.Hour, "delete"},
		{"early delete", "3d", "delete", 3 * day, "delete"},
		{"tie overrides archive", "168h", "archive", 7 * day, "delete"},
		{"tie with delete", "7d", "delete", 7 * day, "delete"},
		{"archive first", "30d", "archive", 7 * day, "archive"},
		{"global deletion first", "30d", "delete", 7 * day, "delete"},
		{"late scan past both deadlines", "30d", "archive", 31 * day, "delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := runningJob()
			job.Labels[ebsv1.JobRetentionPeriodLabel] = tc.period
			job.Status.Phase = ebsv1.JobFailed
			job.Status.EndTime = metav1.NewTime(end)
			var got string
			client := &fakeClient{
				getJobFn: func(context.Context, string, string) (*ebsv1.Job, error) { return job.DeepCopy(), nil },
				archiveFn: func(context.Context, string, string, clientpkg.DeletePreconditions) (*ebsv1.Job, error) {
					got += "archive"
					return job, nil
				},
				deleteFn: func(context.Context, string, string, clientpkg.DeletePreconditions) error {
					got += "delete"
					return nil
				},
			}
			c, clk, _, _ := newTestController(t, end, job, nil, client, true)
			defer c.Queue().ShutDown()
			c.config.HistoryAction = tc.global
			clk.Step(tc.age)
			if err := c.reconcileHistory(context.Background(), job, clk.Now(), false); err != nil || got != tc.want {
				t.Fatalf("action=%q want %q, error=%v", got, tc.want, err)
			}
		})
	}
}

func TestHistoryRequiresDrainedBuild(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name   string
		change func(*fakeClient)
		ready  bool
	}{
		{"released", func(*fakeClient) {}, true},
		{"failed", func(f *fakeClient) { f.historyRepo.Status.Release.Phase = ebsv1.RpmRepoReleaseFailed }, true},
		{"skipped", func(f *fakeClient) { f.historyRepo.Status.Release.Phase = ebsv1.RpmRepoReleaseSkipped }, true},
		{"single without repo", func(f *fakeClient) {
			f.historyBuild.Spec.BuildType = ebsv1.BuildTypeSingle
			f.historyRepo = nil
		}, true},
		{"active build", func(f *fakeClient) { f.historyBuild.Status.Phase = ebsv1.BuildProcessing }, false},
		{"deleting build", func(f *fakeClient) { f.historyBuild.DeletionTimestamp = &now }, false},
		{"active info", func(f *fakeClient) { f.historyInfo.Status.Phase = ebsv1.BuildInfoProcessing }, false},
		{"deleting info", func(f *fakeClient) { f.historyInfo.DeletionTimestamp = &now }, false},
		{"missing repo", func(f *fakeClient) { f.historyRepo = nil }, false},
		{"deleting repo", func(f *fakeClient) { f.historyRepo.DeletionTimestamp = &now }, false},
		{"missing release", func(f *fakeClient) { f.historyRepo.Status.Release = nil }, false},
		{"publishing", func(f *fakeClient) { f.historyRepo.Status.Release.Phase = ebsv1.RpmRepoReleaseCreating }, false},
		{"release checkpoint", func(f *fakeClient) { f.historyRepo.Status.Release.Transition = &ebsv1.ReleaseTransition{} }, false},
		{"repository checkpoint", func(f *fakeClient) {
			f.historyRepo.Status.Repository = &ebsv1.RpmRepoRepositoryStatus{Transition: &ebsv1.RepositoryTransition{}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{
				historyBuild: &ebsv1.Build{Spec: ebsv1.BuildSpec{BuildType: ebsv1.BuildTypeFull}, Status: ebsv1.BuildStatus{Phase: ebsv1.BuildFailed}},
				historyInfo:  &ebsv1.BuildInfo{Status: ebsv1.BuildInfoStatus{Phase: ebsv1.BuildInfoFailed}},
				historyRepo:  &ebsv1.RpmRepo{Status: ebsv1.RpmRepoStatus{Release: &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseReady}}},
			}
			tc.change(client)
			c := &Controller{client: client}
			if err := c.checkHistoryParents(context.Background(), runningJob()); (err == nil) != tc.ready {
				t.Fatalf("ready=%t, err=%v", tc.ready, err)
			}
		})
	}
}

func TestHistoryRevalidatesCandidate(t *testing.T) {
	now := time.Unix(10_000_000, 0)
	job := runningJob()
	job.Status.Phase = ebsv1.JobSucceeded
	job.Status.EndTime = metav1.NewTime(now.Add(-time.Hour))
	job.Labels[ebsv1.JobRetentionPeriodLabel] = "1h"
	for _, tc := range []struct {
		name    string
		change  func(*ebsv1.Job)
		wantErr bool
	}{
		{"recreated", func(j *ebsv1.Job) { j.UID = "new" }, false},
		{"deleting", func(j *ebsv1.Job) { j.DeletionTimestamp = &j.Status.EndTime }, false},
		{"nonterminal", func(j *ebsv1.Job) { j.Status.Phase = ebsv1.JobRunning }, false},
		{"not due", func(j *ebsv1.Job) { j.Status.EndTime = metav1.NewTime(now) }, false},
		{"missing end", func(j *ebsv1.Job) { j.Status.EndTime = metav1.Time{} }, false},
		{"label removed", func(j *ebsv1.Job) { delete(j.Labels, ebsv1.JobRetentionPeriodLabel) }, false},
		{"bad label", func(j *ebsv1.Job) { j.Labels[ebsv1.JobRetentionPeriodLabel] = "0d" }, true},
		{"no build", func(j *ebsv1.Job) { delete(j.Labels, ebsv1.JobBuildNameLabel) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			latest := job.DeepCopy()
			tc.change(latest)
			client := &fakeClient{getJobFn: func(context.Context, string, string) (*ebsv1.Job, error) { return latest, nil }}
			c, _, _, _ := newTestController(t, now, job, nil, client, true)
			defer c.Queue().ShutDown()
			err := c.reconcileHistory(context.Background(), job, now, false)
			if (err != nil) != tc.wantErr || client.getJobCalls != 1 || client.deleteCalls != 0 {
				t.Fatalf("err=%v gets=%d deletes=%d", err, client.getJobCalls, client.deleteCalls)
			}
		})
	}
}

func TestOldJobExpiryScan(t *testing.T) {
	end := time.Unix(10_000_000, 0)
	old := runningJob()
	old.Status.Phase = ebsv1.JobAborted
	old.Status.EndTime = metav1.NewTime(end)
	old.Labels[ebsv1.JobRetentionPeriodLabel] = "30d"
	unlabeled, invalid, pending, second := old.DeepCopy(), old.DeepCopy(), old.DeepCopy(), old.DeepCopy()
	mismatch := old.DeepCopy()
	mismatch.Name = "mismatch"
	unlabeled.Name, invalid.Name, pending.Name, second.Name = "unlabeled", "invalid", "pending", "second"
	delete(unlabeled.Labels, ebsv1.JobRetentionPeriodLabel)
	invalid.Labels[ebsv1.JobRetentionPeriodLabel] = "0h"
	var pages, deletes []string
	client := &fakeClient{
		listHistoryFn: func(context.Context, ebsv1.JobPhase, string, int64) (source.ListPage, error) {
			return source.ListPage{}, nil
		},
		listOldHistoryFn: func(_ context.Context, token string, limit int64) (source.ListPage, error) {
			pages = append(pages, token)
			if token == "" {
				return source.ListPage{Items: []runtime.Object{unlabeled, invalid, pending, old}, Continue: "next"}, nil
			}
			return source.ListPage{Items: []runtime.Object{mismatch, second}}, nil
		},
		getOldJobFn: func(_ context.Context, _, name string) (*ebsv1.Job, error) {
			if name == "unlabeled" || name == "invalid" {
				t.Fatalf("unexpected candidate %s", name)
			}
			latest := old.DeepCopy()
			latest.Name, latest.ResourceVersion = name, "v1:24:1"
			return latest, nil
		},
		archiveStateFn: func(_ context.Context, _, name string) (*ebsv1.JobArchiveState, error) {
			if name == mismatch.Name {
				return &ebsv1.JobArchiveState{UID: "different", Phase: "Transferred"}, nil
			}
			phase := "Transferred"
			if name == "pending" {
				phase = "Stored"
			}
			return &ebsv1.JobArchiveState{UID: string(old.UID), Phase: phase}, nil
		},
		deleteOldFn: func(_ context.Context, latest *ebsv1.Job) error {
			if latest.UID != old.UID || latest.ResourceVersion != "v1:24:1" {
				t.Fatalf("wrong preconditions: %v", latest.ObjectMeta)
			}
			deletes = append(deletes, latest.Name)
			if latest.Name == old.Name {
				return errors.New("concurrent deletion")
			}
			return nil
		},
	}
	c, clk, _, _ := newTestController(t, end.Add(30*24*time.Hour-time.Second), old, nil, client, true)
	defer c.Queue().ShutDown()
	c.config.HistoryAction = "archive"
	if err := c.scanHistory(context.Background()); err != nil || len(deletes) != 0 {
		t.Fatalf("premature deletion=%v err=%v", deletes, err)
	}
	clk.Step(time.Second)
	if err := c.scanHistory(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.config.HistoryGCEnabled = false
	if err := c.scanHistory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pages, []string{"", "next", "", "next"}) || !reflect.DeepEqual(deletes, []string{"job", "second"}) {
		t.Fatalf("pages=%v deletes=%v", pages, deletes)
	}
}
