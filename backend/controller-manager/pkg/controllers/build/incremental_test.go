package build

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	ebsv1 "ebs-api/ebs/v1"
)

func unresolvedIncremental(base string) *ebsv1.Build {
	build := newBuild("project-a", "build-a", "incremental", nil)
	build.Status.BaseBuildRef = &ebsv1.BaseBuildRef{Name: base}
	return build
}

func TestIncrementalSourceInputs(t *testing.T) {
	for _, test := range []struct {
		name    string
		change  func(*ebsv1.Snapshot)
		seed    bool
		invalid bool
	}{
		{name: "unchanged"},
		{name: "main origin", seed: true, change: func(s *ebsv1.Snapshot) { s.Spec.PackageRepos[0].URL += "-other" }},
		{name: "associated commit", seed: true, change: func(s *ebsv1.Snapshot) {
			e := s.Status.PackageRepoStatuses["pkg"]
			source := e.Sources["code"]
			source.CommitID = "2222222222222222222222222222222222222222"
			e.Sources["code"] = source
		}},
		{name: "associated origin", seed: true, change: func(s *ebsv1.Snapshot) {
			e := s.Status.PackageRepoStatuses["pkg"]
			e.SourceManifest.Sources[0].URL += "-other"
			source := e.Sources["code"]
			source.OriginURL = e.SourceManifest.Sources[0].URL
			e.Sources["code"] = source
		}},
		{name: "export", seed: true, change: func(s *ebsv1.Snapshot) {
			s.Status.PackageRepoStatuses["pkg"].SourceManifest.Exports[0].Archive.Prefix = "code"
		}},
		{name: "transport only", change: func(s *ebsv1.Snapshot) {
			e := s.Status.PackageRepoStatuses["pkg"]
			e.CloneURL += "-moved"
			source := e.Sources["code"]
			source.CloneURL += "-moved"
			e.Sources["code"] = source
			s.Status.PackageRepoStatuses["pkg"] = e
		}},
		{name: "exclude order", change: func(s *ebsv1.Snapshot) {
			s.Status.PackageRepoStatuses["pkg"].SourceManifest.Exports[0].Exclude = []string{"b", "a"}
		}},
		{name: "resolution failure", seed: true, change: func(s *ebsv1.Snapshot) {
			e := s.Status.PackageRepoStatuses["pkg"]
			e.Error = &ebsv1.PackageRepoError{Message: "source code: resolve failed"}
			s.Status.PackageRepoStatuses["pkg"] = e
		}},
		{name: "incomplete successful baseline", invalid: true, change: func(s *ebsv1.Snapshot) {
			e := s.Status.PackageRepoStatuses["pkg"]
			e.SourceManifest = nil
			s.Status.PackageRepoStatuses["pkg"] = e
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			api.builds[key("project-a", "build-a")] = unresolvedIncremental("previous")
			current := snapshotWithCommits("build-a", map[string]string{"pkg": "a"})
			e := current.Status.PackageRepoStatuses["pkg"]
			e.SourceManifest = &ebsv1.SourceManifest{
				Version: 1, Present: true,
				Sources: []ebsv1.SourceRepository{{Name: "code", URL: "https://example.test/code.git", Ref: "refs/heads/main"}},
				Exports: []ebsv1.SourceExport{{Source: "code", Archive: &ebsv1.SourceArchive{Path: "code.tar.gz"}, Exclude: []string{"a", "b"}}},
			}
			e.Sources = map[string]ebsv1.SourceStatus{"code": {
				OriginURL: "https://example.test/code.git", CommitID: e.CommitID, CloneURL: "git-server:///git/code.git",
			}}
			current.Status.PackageRepoStatuses["pkg"] = e
			previous := current.DeepCopy()
			previous.Name = "previous"
			if test.change != nil {
				test.change(previous)
			}
			api.storeSnapshot(current)
			api.storeSnapshot(previous)
			api.storeBuildInfo(&ebsv1.BuildInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "previous", Namespace: "project-a"},
				Status:     ebsv1.BuildInfoStatus{Phase: ebsv1.BuildInfoCompleted},
			})
			c := newTestController(t, api, newTestClock())
			_, err := c.sync(context.Background(), "project-a/build-a")
			if test.invalid {
				if err == nil || !controller.IsPermanent(err) {
					t.Fatalf("want permanent error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := api.build("project-a", "build-a").Spec.Packages
			if len(got) != 0 && !test.seed || test.seed && !reflect.DeepEqual(got, []string{"pkg"}) {
				t.Fatalf("packages=%v, want seed=%v", got, test.seed)
			}
		})
	}
}

func snapshotWithCommits(name string, commits map[string]string) *ebsv1.Snapshot {
	statuses := make(map[string]ebsv1.PackageRepoStatus, len(commits))
	repos := make([]ebsv1.PackageRepo, 0, len(commits))
	for repo, commit := range commits {
		statuses[repo] = ebsv1.PackageRepoStatus{
			CommitID:       fmt.Sprintf("%x", sha1.Sum([]byte(commit))),
			CloneURL:       "git-server:///git/" + repo,
			SourceManifest: &ebsv1.SourceManifest{Version: 1},
		}
		repos = append(repos, ebsv1.PackageRepo{Name: repo, URL: "https://example.test/" + repo})
	}
	return &ebsv1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "project-a"},
		Spec:       ebsv1.SnapshotSpec{PackageRepos: repos},
		Status: ebsv1.SnapshotStatus{
			Phase:               ebsv1.SnapshotActive,
			PackageRepoStatuses: statuses,
		},
	}
}

func TestSameSourceInputsIgnoresManifestOrder(t *testing.T) {
	current := snapshotWithCommits("current", map[string]string{"pkg": "a"}).Status.PackageRepoStatuses["pkg"]
	current.SourceManifest = &ebsv1.SourceManifest{
		Version: 1, Present: true,
		Sources: []ebsv1.SourceRepository{
			{Name: "a", URL: "https://example.test/a", Ref: "refs/heads/main"},
			{Name: "b", URL: "https://example.test/b", Ref: "refs/heads/main"},
		},
		Exports: []ebsv1.SourceExport{{Source: "a", Directory: "a"}, {Source: "b", Directory: "b"}},
	}
	current.Sources = map[string]ebsv1.SourceStatus{}
	for _, source := range current.SourceManifest.Sources {
		current.Sources[source.Name] = ebsv1.SourceStatus{
			OriginURL: source.URL, CloneURL: "git-server:///git/" + source.Name, CommitID: current.CommitID,
		}
	}
	previous := current.DeepCopy()
	previous.SourceManifest.Sources[0], previous.SourceManifest.Sources[1] = previous.SourceManifest.Sources[1], previous.SourceManifest.Sources[0]
	previous.SourceManifest.Exports[0], previous.SourceManifest.Exports[1] = previous.SourceManifest.Exports[1], previous.SourceManifest.Exports[0]
	before := previous.DeepCopy()
	if !sameSourceInputs(current, *previous) {
		t.Fatal("ordering changed build inputs")
	}
	if !reflect.DeepEqual(before, previous) {
		t.Fatal("comparison mutated Snapshot inputs")
	}
}

func TestIncrementalPackagesUsePublishedBaselineAndFailedPackages(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("build-prev")
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a", "glibc": "b", "zlib": "c"}))
	api.storeSnapshot(snapshotWithCommits("build-prev", map[string]string{"gcc": "a", "glibc": "old", "removed": "r"}))
	api.storeBuildInfo(&ebsv1.BuildInfo{
		ObjectMeta: metav1.ObjectMeta{Name: "build-prev", Namespace: "project-a"},
		Status: ebsv1.BuildInfoStatus{
			Phase: ebsv1.BuildInfoCompleted,
			SpecResults: ebsv1.SpecResults{
				"gcc/" + "gcc":         {SpecName: "gcc", Status: ebsv1.SpecRpmDependsMissing},
				"removed/" + "removed": {Status: ebsv1.SpecPrepareFailed},
			},
		},
	})
	api.storeRpmRepo(&ebsv1.RpmRepo{ObjectMeta: metav1.ObjectMeta{Name: "build-a", Namespace: "project-a"}})
	c := newTestController(t, api, newTestClock())
	result, err := c.sync(context.Background(), "project-a/build-a")
	if err != nil || result != (controller.ReconcileResult{}) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	stored := api.build("project-a", "build-a")
	if !reflect.DeepEqual(stored.Spec.Packages, []string{"gcc", "glibc", "zlib"}) || stored.Status.Phase != ebsv1.BuildPrepared {
		t.Fatalf("Build after resolution: spec=%+v status=%+v", stored.Spec, stored.Status)
	}
	if api.CallCount("UpdateBuild ") != 1 || api.CallCount("UpdateBuildStatus ") != 1 || api.CallCount("GetRpmRepo") == 0 {
		t.Fatalf("unexpected first-round calls: %v", api.Calls())
	}
	if api.CallCount("GetBuildInfo project-a/build-prev") != 1 {
		t.Fatalf("historical BuildInfo read count is not one: %v", api.Calls())
	}
}

func TestIncrementalEmptySeedIsResolved(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("build-prev")
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
	api.storeSnapshot(snapshotWithCommits("build-prev", map[string]string{"gcc": "a"}))
	api.storeBuildInfo(&ebsv1.BuildInfo{
		ObjectMeta: metav1.ObjectMeta{Name: "build-prev", Namespace: "project-a"},
		Status:     ebsv1.BuildInfoStatus{Phase: ebsv1.BuildInfoCompleted},
	})
	c := newTestController(t, api, newTestClock())
	if _, err := c.sync(context.Background(), "project-a/build-a"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	stored := api.build("project-a", "build-a")
	if len(stored.Spec.Packages) != 0 || api.CallCount("UpdateBuild ") != 0 || api.CallCount("CreateRpmRepo ") != 1 {
		t.Fatalf("empty seed was not resolved: spec=%+v status=%+v calls=%v", stored.Spec, stored.Status, api.Calls())
	}
}

func TestIncrementalMissingHistoricalChildIsNotAnEmptyBaseline(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("build-prev")
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
	c := newTestController(t, api, newTestClock())
	if _, err := c.sync(context.Background(), "project-a/build-a"); !controller.IsPermanent(err) {
		t.Fatalf("missing historical Snapshot must be permanent, got %v", err)
	}
	if api.CallCount("UpdateBuild ") != 0 || api.CallCount("UpdateBuildStatus ") != 0 {
		t.Fatalf("missing history must not be treated as empty: %v", api.Calls())
	}
}

func TestIncrementalActiveSnapshotMissingPackageStatusFails(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("")
	snapshot := snapshotWithCommits("build-a", map[string]string{"gcc": "a"})
	delete(snapshot.Status.PackageRepoStatuses, "gcc")
	api.storeSnapshot(snapshot)
	c := newTestController(t, api, newTestClock())
	if _, err := c.sync(context.Background(), "project-a/build-a"); !controller.IsPermanent(err) {
		t.Fatalf("missing package status must be permanent, got %v", err)
	}
	if api.CallCount("UpdateBuild ") != 0 || api.CallCount("UpdateBuildStatus ") != 0 {
		t.Fatalf("incomplete Snapshot must not resolve packages: %v", api.Calls())
	}
}

func TestIncrementalUpdateUnknownConfirmsOriginalPackages(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(map[bool]string{false: "not applied", true: "applied"}[applied], func(t *testing.T) {
			api := newFakeAPI()
			api.builds[key("project-a", "build-a")] = unresolvedIncremental("")
			api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
			api.hooks.updateBuild = func(request *ebsv1.Build) (*ebsv1.Build, error) {
				if applied {
					if _, err := api.commitBuild(request); err != nil {
						t.Fatalf("commit: %v", err)
					}
				}
				return nil, &clientpkg.WriteError{
					Operation: "update",
					Outcome:   clientpkg.WriteUnknown,
					Err:       errors.New("response lost"),
				}
			}
			c := newTestController(t, api, newTestClock())
			result, err := c.sync(context.Background(), "project-a/build-a")
			if err != nil {
				t.Fatalf("sync: %v", err)
			}
			if applied {
				if !reflect.DeepEqual(api.build("project-a", "build-a").Spec.Packages, []string{"gcc"}) || result != (controller.ReconcileResult{}) {
					t.Fatalf("applied write was not confirmed: result=%+v", result)
				}
			} else if result.RequeueAfter != conflictRequeueDelay || len(api.build("project-a", "build-a").Spec.Packages) != 0 {
				t.Fatalf("unapplied write was incorrectly confirmed: result=%+v", result)
			}
			if api.CallCount("UpdateBuild ") != 1 {
				t.Fatalf("unknown PUT was replayed: %v", api.Calls())
			}
		})
	}
}

func TestIncrementalUpdateRejectionHandling(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		requeue    bool
		wantError  bool
		permanent  bool
	}{
		{name: "deleted", statusCode: 404},
		{name: "conflict", statusCode: 409, requeue: true},
		{name: "unavailable", statusCode: 503, wantError: true},
		{name: "forbidden", statusCode: 403, wantError: true, permanent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI()
			api.builds[key("project-a", "build-a")] = unresolvedIncremental("")
			api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
			writeErr := &clientpkg.WriteError{
				Operation:  "update",
				Outcome:    clientpkg.WriteRejected,
				StatusCode: tc.statusCode,
				Err:        errors.New("update rejected"),
			}
			api.hooks.updateBuild = func(*ebsv1.Build) (*ebsv1.Build, error) { return nil, writeErr }
			beforeConflicts := counterValue(t, metricStatusUpdateConflicts)
			c := newTestController(t, api, newTestClock())
			result, err := c.sync(context.Background(), "project-a/build-a")
			wantResult := controller.ReconcileResult{}
			if tc.requeue {
				wantResult.RequeueAfter = conflictRequeueDelay
			}
			if result != wantResult || (err != nil) != tc.wantError || controller.IsPermanent(err) != tc.permanent {
				t.Fatalf("result=%+v err=%v, want result=%+v error=%t permanent=%t",
					result, err, wantResult, tc.wantError, tc.permanent)
			}
			if tc.wantError && !tc.permanent && !errors.Is(err, writeErr) {
				t.Fatalf("transient rejection was not preserved: %v", err)
			}
			if api.CallCount("GetBuild ") != 2 || api.CallCount("UpdateBuild ") != 1 || api.CallCount("UpdateBuildStatus ") != 0 {
				t.Fatalf("rejected spec update must not confirm or advance status: %v", api.Calls())
			}
			assertCounterDelta(t, metricStatusUpdateConflicts, beforeConflicts, 0)
		})
	}
}

func TestIncrementalSpecWriteDoesNotOverrideAbortedBuild(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("")
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
	api.hooks.updateBuild = func(*ebsv1.Build) (*ebsv1.Build, error) {
		aborted := api.build("project-a", "build-a")
		aborted.Status.Phase = ebsv1.BuildAborted
		api.storeBuild(aborted)
		return nil, &clientpkg.WriteError{
			Operation: "update",
			Outcome:   clientpkg.WriteUnknown,
			Err:       errors.New("response lost"),
		}
	}
	c := newTestController(t, api, newTestClock())
	result, err := c.sync(context.Background(), "project-a/build-a")
	if err != nil || result != (controller.ReconcileResult{}) || api.CallCount("UpdateBuildStatus ") != 0 {
		t.Fatalf("aborted Build was advanced: result=%+v err=%v calls=%v", result, err, api.Calls())
	}
}

func TestIncrementalSpecWritePreflightConflictRequeues(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("")
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
	reads := 0
	api.hooks.getBuild = func(project, name string) (*ebsv1.Build, error) {
		reads++
		if reads == 2 {
			concurrent := api.build(project, name)
			concurrent.Annotations = map[string]string{"other-writer": "updated"}
			api.storeBuild(concurrent)
		}
		return api.build(project, name), nil
	}
	c := newTestController(t, api, newTestClock())
	result, err := c.sync(context.Background(), "project-a/build-a")
	if err != nil || result.RequeueAfter != conflictRequeueDelay || api.CallCount("UpdateBuild ") != 0 || api.CallCount("UpdateBuildStatus ") != 0 {
		t.Fatalf("conflict was not deferred: result=%+v err=%v calls=%v", result, err, api.Calls())
	}
}

func TestIncrementalSpecWriteIsIdempotentAcrossReconcile(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("")
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a"}))
	api.hooks.updateStatus = func(*ebsv1.Build) (*ebsv1.Build, error) {
		return nil, &clientpkg.WriteError{
			Operation:  "update-status",
			Outcome:    clientpkg.WriteRejected,
			StatusCode: 409,
			Err:        errors.New("conflict"),
		}
	}
	c := newTestController(t, api, newTestClock())
	if result, err := c.sync(context.Background(), "project-a/build-a"); err != nil || result.RequeueAfter == 0 {
		t.Fatalf("first sync: result=%+v err=%v", result, err)
	}
	api.hooks.updateStatus = nil
	if _, err := newTestController(t, api, newTestClock()).sync(context.Background(), "project-a/build-a"); err != nil {
		t.Fatalf("sync after restart: %v", err)
	}
	if api.CallCount("UpdateBuild ") != 1 || api.build("project-a", "build-a").Status.Phase != ebsv1.BuildPrepared {
		t.Fatalf("package write was replayed or phase did not advance: %v", api.Calls())
	}
}
