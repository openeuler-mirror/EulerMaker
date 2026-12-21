package rpmrepo

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clientpkg "controller-manager/pkg/clients/apiserver"
	ebsv1 "ebs-api/ebs/v1"
)

func TestDirectRpmRepoDeletionDrainsBeforeFinalizing(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	repo := newRpmRepo(testBuild)
	now := metav1.Now()
	repo.DeletionTimestamp = &now
	repo.Finalizers = []string{ebsv1.RpmRepoCleanupFinalizer, "other/controller"}
	repo.Status.Release = &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseFailed}
	repo.Status.Repository = &ebsv1.RpmRepoRepositoryStatus{Transition: &ebsv1.RepositoryTransition{RepositoryUID: "pending"}}
	client.RpmRepos[key(testProject, testBuild)] = repo
	drained := false
	drainCalls := 0
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) {
		drainCalls++
		return drained, nil
	}
	c := newTestController(t, client, artifacts, testConfig())
	run := func() {
		t.Helper()
		if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if len(client.Updates) != 0 || client.RpmRepos[key(testProject, testBuild)].Status.Repository.Transition == nil {
		t.Fatal("pending work must retain the checkpoint and finalizer")
	}
	drained = true
	run()
	ack := client.RpmRepos[key(testProject, testBuild)].DeepCopy()
	if !meta.IsStatusConditionTrue(ack.Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) || len(client.Updates) != 0 {
		t.Fatal("acknowledgment must precede finalizer removal")
	}
	// A restarted controller finishes deletion from the persisted acknowledgment.
	c = newTestController(t, client, artifacts, testConfig())
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) { return false, nil }
	run()
	if len(client.Updates) != 0 || len(artifacts.DeleteBuildRequests) != 0 {
		t.Fatal("release cleanup must finish before process repository cleanup")
	}
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) {
		return false, fmt.Errorf("release cleanup unavailable")
	}
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err == nil {
		t.Fatal("release cleanup error was lost")
	}
	if len(client.Updates) != 0 || len(artifacts.DeleteBuildRequests) != 0 {
		t.Fatal("release cleanup error must retain finalizer and process repositories")
	}
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) { return true, nil }
	artifacts.DeleteBuildRepositoriesFunc = func(context.Context, string, string) (bool, error) {
		return false, nil
	}
	run()
	if len(client.Updates) != 0 {
		t.Fatal("removed finalizer before repository cleanup completed")
	}
	artifacts.DeleteBuildRepositoriesFunc = func(context.Context, string, string) (bool, error) {
		return true, nil
	}
	run()
	current := client.RpmRepos[key(testProject, testBuild)]
	if drainCalls != 2 {
		t.Fatalf("initial release cleanup calls: calls=%d", drainCalls)
	}
	if !slices.Equal(current.Finalizers, []string{"other/controller"}) || !reflect.DeepEqual(current.Status, ack.Status) {
		t.Fatalf("cleanup changed business status or another finalizer: %+v", current)
	}
	if len(artifacts.SubmitRepositoryRequests) != 0 || len(artifacts.SubmitReleaseRequests) != 0 {
		t.Fatal("deletion submitted new work")
	}
	if !reflect.DeepEqual(artifacts.DeleteBuildRequests, [][2]string{
		{testProject, testBuild}, {testProject, testBuild},
	}) {
		t.Fatalf("unexpected cleanup scope: %v", artifacts.DeleteBuildRequests)
	}
}

func TestRepositoryCleanupFailureRetainsFinalizer(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	repo := newRpmRepo(testBuild)
	now := metav1.Now()
	repo.DeletionTimestamp, repo.Finalizers = &now, []string{ebsv1.RpmRepoCleanupFinalizer}
	repo.Status.Conditions = []metav1.Condition{{Type: ebsv1.RpmRepoConditionCleanupReady, Status: metav1.ConditionTrue}}
	client.RpmRepos[key(testProject, testBuild)] = repo
	artifacts.DeleteBuildRepositoriesFunc = func(context.Context, string, string) (bool, error) {
		return false, fmt.Errorf("cleanup response lost")
	}
	c := newTestController(t, client, artifacts, testConfig())
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err == nil || len(client.Updates) != 0 {
		t.Fatalf("unconfirmed cleanup removed finalizer: %v", err)
	}
	artifacts.DeleteBuildRepositoriesFunc = func(context.Context, string, string) (bool, error) { return true, nil }
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil || len(client.Updates) != 1 {
		t.Fatalf("cleanup retry: %v, updates=%d", err, len(client.Updates))
	}
}

func TestCleanupDrainsCreatingRelease(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	build := newBuild(testBuild)
	build.Status.BaseBuildRef = &ebsv1.BaseBuildRef{}
	now := metav1.Now()
	build.DeletionTimestamp = &now
	client.Builds[key(testProject, testBuild)] = build
	repo := newRpmRepo(testBuild)
	repo.Status.Release = &ebsv1.RpmRepoReleaseStatus{
		Phase: ebsv1.RpmRepoReleaseCreating, Transition: &ebsv1.ReleaseTransition{SourceRepositoryUID: "source"},
	}
	client.RpmRepos[key(testProject, testBuild)] = repo
	c := newTestController(t, client, artifacts, testConfig())
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	current := client.RpmRepos[key(testProject, testBuild)]
	if current.Status.Release.Transition != nil || !meta.IsStatusConditionTrue(current.Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
		t.Fatalf("prepared release not drained: %+v", current.Status)
	}
	if len(artifacts.DeleteBuildRequests) != 0 {
		t.Fatal("parent deletion must preserve process repositories for Job cleanup")
	}
	if !reflect.DeepEqual(artifacts.DeleteReleaseRequests, [][2]string{{testProject, testBuild}}) {
		t.Fatalf("CleanupReady must follow release deletion: %v", artifacts.DeleteReleaseRequests)
	}
}

func TestRpmRepoFinalizerWriteRecovery(t *testing.T) {
	for _, outcome := range []string{"success", "conflict", "unknown-applied", "unknown-unapplied"} {
		t.Run(outcome, func(t *testing.T) {
			client, artifacts := NewFakeClient(), NewFakeArtifactManager()
			repo := newRpmRepo(testBuild)
			now := metav1.Now()
			repo.DeletionTimestamp, repo.Finalizers = &now, []string{ebsv1.RpmRepoCleanupFinalizer}
			repo.Status.Conditions = []metav1.Condition{{Type: ebsv1.RpmRepoConditionCleanupReady, Status: metav1.ConditionTrue}}
			client.RpmRepos[key(testProject, testBuild)] = repo
			if outcome != "success" {
				client.UpdateHook = func(request, current *ebsv1.RpmRepo) (*ebsv1.RpmRepo, error) {
					if outcome == "unknown-applied" {
						delete(client.RpmRepos, key(testProject, testBuild))
					}
					write := &clientpkg.WriteError{Outcome: clientpkg.WriteUnknown, Err: fmt.Errorf("response lost")}
					if outcome == "conflict" {
						write.Outcome, write.StatusCode = clientpkg.WriteRejected, 409
					}
					return nil, write
				}
			}
			c := newTestController(t, client, artifacts, testConfig())
			_, err := c.sync(context.Background(), key(testProject, testBuild))
			pending := outcome == "conflict" || outcome == "unknown-unapplied"
			if (err != nil) != pending || len(client.Updates) != 1 {
				t.Fatalf("pending=%t writes=%d error=%v", pending, len(client.Updates), err)
			}
			if pending {
				current := client.RpmRepos[key(testProject, testBuild)]
				if !slices.Contains(current.Finalizers, ebsv1.RpmRepoCleanupFinalizer) {
					t.Fatal("unconfirmed removal lost finalizer")
				}
				current.ResourceVersion = "99"
				client.UpdateHook = nil
				if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
					t.Fatal(err)
				}
				if client.Updates[1].ResourceVersion != "99" {
					t.Fatal("replayed stale resource version")
				}
			}
			if client.RpmRepos[key(testProject, testBuild)] != nil {
				t.Fatal("RpmRepo was not removed")
			}
		})
	}
}

func TestDeletingBuildWaitsForSubmissionFence(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	build := newBuild(testBuild)
	build.Status.BaseBuildRef = &ebsv1.BaseBuildRef{}
	now := metav1.Now()
	build.DeletionTimestamp = &now
	client.Builds[key(testProject, testBuild)] = build
	repo := newRpmRepo(testBuild)
	repo.Status.Repository = &ebsv1.RpmRepoRepositoryStatus{Transition: &ebsv1.RepositoryTransition{
		RepositoryUID: "inflight", Inputs: []ebsv1.RepositoryInput{{JobName: "job", SpecName: "gcc"}},
	}}
	// Failed releases may still carry an abandoned materialization checkpoint.
	repo.Status.Release = &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseFailed}
	client.RpmRepos[key(testProject, testBuild)] = repo
	drained := false
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) {
		return drained, nil
	}
	c := newTestController(t, client, artifacts, testConfig())
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if client.RpmRepos[key(testProject, testBuild)].Status.Repository.Transition == nil {
		t.Fatal("running work lost its checkpoint")
	}
	drained = true
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if client.RpmRepos[key(testProject, testBuild)].Status.Repository.Transition != nil {
		t.Fatal("settled work retained its checkpoint")
	}
	if len(artifacts.SubmitRepositoryRequests) != 0 || len(artifacts.SubmitReleaseRequests) != 0 {
		t.Fatal("cleanup submitted new work")
	}
}

func TestDeletingBuildRetainsCheckpointUntilReleaseDeletionConfirmed(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	build := newBuild(testBuild)
	build.Status.Phase = ebsv1.BuildFailed
	build.Spec.Publish = new(false)
	now := metav1.Now()
	build.DeletionTimestamp = &now
	client.Builds[key(testProject, testBuild)] = build
	repo := inFlightReleaseRepo(testBuild)
	repo.Status.Release.Phase = ebsv1.RpmRepoReleaseFailed
	client.RpmRepos[key(testProject, testBuild)] = repo
	drained := false
	cleanupErr := fmt.Errorf("request outcome unknown")
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) {
		return drained, cleanupErr
	}
	c := newTestController(t, client, artifacts, testConfig())
	for _, failure := range []error{cleanupErr, &artifactError{kind: artifactNotFound}} {
		cleanupErr = failure
		if _, err := c.sync(context.Background(), key(testProject, testBuild)); err == nil {
			t.Fatal("unknown release must block cleanup")
		}
	}
	cleanupErr = nil
	if result, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil || result.RequeueAfter != 5*time.Second {
		t.Fatalf("pending stop: %+v, %v", result, err)
	}
	if client.RpmRepos[key(testProject, testBuild)].Status.Release.Transition == nil {
		t.Fatal("unresolved release checkpoint disappeared")
	}
	if client.ReleaseAdmissionCalls != 0 {
		t.Fatal("unpublished build released admission before release cleanup finished")
	}
	// A restarted controller can discard even a never-submitted request after the fence is confirmed.
	c = newTestController(t, client, artifacts, testConfig())
	drained = true
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if client.RpmRepos[key(testProject, testBuild)].Status.Release.Transition != nil {
		t.Fatal("stopped release checkpoint not drained")
	}
	if client.ReleaseAdmissionCalls != 1 {
		t.Fatal("unpublished build did not release admission after release cleanup")
	}
	if len(artifacts.SubmitReleaseRequests) != 0 || len(artifacts.SubmitRepositoryRequests) != 0 {
		t.Fatal("deletion must not submit work")
	}
}

func TestDeletingBuildInfoDrainsFailedRelease(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	client.Builds[key(testProject, testBuild)] = newBuild(testBuild)
	now := metav1.Now()
	client.BuildInfos[key(testProject, testBuild)] = &ebsv1.BuildInfo{ObjectMeta: metav1.ObjectMeta{Name: testBuild, Namespace: testProject, DeletionTimestamp: &now}}
	repo := inFlightReleaseRepo(testBuild)
	repo.Status.Release.Phase = ebsv1.RpmRepoReleaseFailed
	client.RpmRepos[key(testProject, testBuild)] = repo
	c := newTestController(t, client, artifacts, testConfig())
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if current := client.RpmRepos[key(testProject, testBuild)]; current.Status.Release.Transition != nil || !meta.IsStatusConditionTrue(current.Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
		t.Fatal("BuildInfo deletion did not drain checkpoint")
	}
	if client.ReleaseAdmissionCalls != 0 {
		t.Fatal("BuildInfo deletion released admission for a live Build")
	}
	if len(artifacts.SubmitReleaseRequests) != 0 || len(artifacts.SubmitRepositoryRequests) != 0 {
		t.Fatal("cleanup created external work")
	}
}

func TestCleanupAcknowledgmentStopsFutureProduction(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	build := newBuild(testBuild)
	build.Status.BaseBuildRef = &ebsv1.BaseBuildRef{}
	now := metav1.Now()
	build.DeletionTimestamp = &now
	client.Builds[key(testProject, testBuild)] = build
	repo := newRpmRepo(testBuild)
	repo.Status.Release = &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseSkipped}
	repo.Generation = 3
	repo.Status.Conditions = []metav1.Condition{{
		Type: ebsv1.RpmRepoConditionRepositoryReady, Status: metav1.ConditionTrue,
		Reason: ebsv1.RpmRepoReasonRepositoryCreated, LastTransitionTime: now,
	}}
	client.RpmRepos[key(testProject, testBuild)] = repo
	c := newTestController(t, client, artifacts, testConfig())
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(client.RpmRepos[key(testProject, testBuild)].Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
		t.Fatal("a terminal repository with no checkpoints still needs explicit acknowledgment")
	}
	conditions := client.RpmRepos[key(testProject, testBuild)].Status.Conditions
	ack := meta.FindStatusCondition(conditions, ebsv1.RpmRepoConditionCleanupReady)
	if ack.Reason != ebsv1.RpmRepoReasonOperationsDrained || ack.ObservedGeneration != 3 || ack.LastTransitionTime.IsZero() {
		t.Fatalf("incomplete acknowledgment: %+v", ack)
	}
	if !meta.IsStatusConditionTrue(conditions, ebsv1.RpmRepoConditionRepositoryReady) {
		t.Fatal("cleanup replaced the business condition")
	}
	// The producer remains stopped even when the parent or BuildInfo disappears after acknowledgment.
	delete(client.Builds, key(testProject, testBuild))
	writes := len(client.StatusWrites)
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if len(client.StatusWrites) != writes || len(artifacts.SubmitRepositoryRequests) != 0 || len(artifacts.SubmitReleaseRequests) != 0 {
		t.Fatal("acknowledged repository resumed production")
	}
	if !reflect.DeepEqual(artifacts.DeleteReleaseRequests, [][2]string{{testProject, testBuild}}) {
		t.Fatalf("unexpected release cleanup scope or repeated request: %v", artifacts.DeleteReleaseRequests)
	}
}

func TestPublishedDeletionRollsBackBeforeDraining(t *testing.T) {
	client, artifacts := NewFakeClient(), NewFakeArtifactManager()
	repo := newRpmRepo(testBuild)
	client.RpmRepos[key(testProject, testBuild)] = repo
	now := metav1.Now()
	client.Builds[key(testProject, testBuild)] = &ebsv1.Build{
		ObjectMeta: metav1.ObjectMeta{Name: testBuild, Namespace: testProject, DeletionTimestamp: &now},
		Spec:       ebsv1.BuildSpec{Arch: "arch"},
		Status:     ebsv1.BuildStatus{Phase: ebsv1.BuildSuccess, Stage: ebsv1.BuildStagePublish, BaseBuildRef: &ebsv1.BaseBuildRef{Name: "previous"}},
	}
	ready := false
	artifacts.RollbackBuildReleaseFunc = func(_ context.Context, project, build, arch, previous string) (bool, error) {
		if project != testProject || build != testBuild || arch != "arch" || previous != "previous" {
			t.Fatal("incorrect rollback target")
		}
		return ready, nil
	}
	drained := false
	cleanupDone := false
	client.ReleaseAdmissionHook = func(*ebsv1.Build) error {
		if !ready {
			t.Fatal("admission released before current detachment")
		}
		return client.ReleaseAdmissionErr
	}
	artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) {
		if !ready || client.ReleaseAdmissionCalls == 0 {
			t.Fatal("release cleanup started before rollback and admission release")
		}
		drained = true
		return cleanupDone, nil
	}
	c := newTestController(t, client, artifacts, testConfig())
	if result, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil || result.RequeueAfter == 0 || drained {
		t.Fatalf("pending rollback: %v %v", result, err)
	}
	if client.ReleaseAdmissionCalls != 0 {
		t.Fatal("pending rollback released admission")
	}
	ready = true
	client.ReleaseAdmissionErr = fmt.Errorf("admission write response lost")
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err == nil || drained {
		t.Fatal("cleanup continued without admission acknowledgement")
	}
	client.ReleaseAdmissionErr = nil
	if result, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil || result.RequeueAfter == 0 || !drained {
		t.Fatalf("release cleanup should still be pending: %+v %v", result, err)
	}
	if client.ReleaseAdmissionCalls != 2 || meta.IsStatusConditionTrue(client.RpmRepos[key(testProject, testBuild)].Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
		t.Fatal("admission must be released before cleanup completes")
	}
	cleanupDone = true
	if _, err := c.sync(context.Background(), key(testProject, testBuild)); err != nil {
		t.Fatal(err)
	}
	if !drained || !meta.IsStatusConditionTrue(client.RpmRepos[key(testProject, testBuild)].Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
		t.Fatal("cleanup not acknowledged")
	}
}

func TestDeletionDetachesReleaseBeforeTerminalSuccess(t *testing.T) {
	for _, phase := range []ebsv1.BuildPhase{ebsv1.BuildAborted, ebsv1.BuildFailed} {
		t.Run(string(phase), func(t *testing.T) {
			client, artifacts := NewFakeClient(), NewFakeArtifactManager()
			k := key(testProject, testBuild)
			build := newBuild(testBuild)
			now := metav1.Now()
			build.DeletionTimestamp = &now
			build.Status.Phase = phase
			client.Builds[k] = build
			client.RpmRepos[k] = inFlightReleaseRepo(testBuild)
			c := newTestController(t, client, artifacts, testConfig())
			var attempts int
			previous := ""
			if phase == ebsv1.BuildAborted {
				previous = "previous"
			}
			artifacts.RollbackBuildReleaseFunc = func(_ context.Context, project, name, arch, target string) (bool, error) {
				if build.Status.BaseBuildRef == nil || project != testProject || name != testBuild || arch != testArch || target != previous {
					t.Fatal("unexpected rollback target")
				}
				attempts++
				switch attempts {
				case 1:
					return false, nil
				case 2:
					return false, context.DeadlineExceeded
				}
				return true, nil
			}
			artifacts.DeleteBuildReleasesFunc = func(context.Context, string, string) (bool, error) {
				if attempts != 3 || client.ReleaseAdmissionCalls != 1 {
					t.Fatal("premature release cleanup")
				}
				return true, nil
			}
			if _, err := c.sync(context.Background(), k); err == nil {
				t.Fatal("unresolved baseline allowed rollback")
			}
			build.Status.BaseBuildRef = &ebsv1.BaseBuildRef{Name: previous}
			if res, err := c.sync(context.Background(), k); err != nil || res.RequeueAfter == 0 {
				t.Fatal(res, err)
			}
			if _, err := c.sync(context.Background(), k); err == nil || client.ReleaseAdmissionCalls != 0 ||
				client.RpmRepos[k].Status.Release.Transition == nil {
				t.Fatal("rollback failure lost checkpoint or admission")
			}
			if _, err := c.sync(context.Background(), k); err != nil || !meta.IsStatusConditionTrue(client.RpmRepos[k].Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
				t.Fatal("rollback retry failed", err)
			}
		})
	}
}
