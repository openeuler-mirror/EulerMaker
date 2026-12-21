package build

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	ebsv1 "ebs-api/ebs/v1"
)

func unresolvedIncremental(base string) *ebsv1.Build {
	build := newBuild("project-a", "build-a", "incremental", nil)
	// Exercise seed selection independently of the publication baseline check.
	build.Spec.Publish = new(false)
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
			api.storeBuild(newBuild("project-a", "previous", ebsv1.BuildTypeFull, nil))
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

func TestIncrementalSeedsCombineChangedRepositoriesAndFailedSpecs(t *testing.T) {
	api := newFakeAPI()
	api.builds[key("project-a", "build-a")] = unresolvedIncremental("build-prev")
	api.storeBuild(newBuild("project-a", "build-prev", ebsv1.BuildTypeFull, nil))
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"gcc": "a", "kernel": "b", "zlib": "c"}))
	api.storeSnapshot(snapshotWithCommits("build-prev", map[string]string{"gcc": "a", "kernel": "old", "removed": "r"}))
	api.storeBuildInfo(&ebsv1.BuildInfo{
		ObjectMeta: metav1.ObjectMeta{Name: "build-prev", Namespace: "project-a"},
		Status: ebsv1.BuildInfoStatus{
			Phase: ebsv1.BuildInfoCompleted,
			SpecResults: ebsv1.SpecResults{
				"gcc/gcc.spec":            {SpecName: "gcc", Status: ebsv1.SpecRpmDependsMissing},
				"gcc/extra.spec":          {Status: ebsv1.SpecPrepareFailed},
				"kernel/haoc-kernel.spec": {Status: ebsv1.SpecBuildFailed},
				"kernel/kernel-rt.spec":   {Status: ebsv1.SpecBuildFailed},
				"removed/removed.spec":    {Status: ebsv1.SpecPrepareFailed},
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
	want := []string{"gcc/extra.spec", "gcc/gcc.spec", "kernel", "zlib"}
	if !slices.Equal(stored.Spec.Packages, want) || stored.Status.Phase != ebsv1.BuildPrepared {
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
	api.storeBuild(newBuild("project-a", "build-prev", ebsv1.BuildTypeFull, nil))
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

func seedBaselineRound(api *fakeAPI, name string, typ ebsv1.BuildType, base string, results ebsv1.SpecResults) {
	build := newBuild("project-a", name, typ, nil)
	build.Status.Phase = ebsv1.BuildSuccess
	build.Status.Stage = ebsv1.BuildStagePublish
	build.Status.BaseBuildRef = &ebsv1.BaseBuildRef{Name: base}
	api.storeBuild(build)
	api.storeBuildInfo(&ebsv1.BuildInfo{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "project-a"},
		Status:     ebsv1.BuildInfoStatus{Phase: ebsv1.BuildInfoCompleted, SpecResults: results},
	})
}

func TestIncrementalInheritsUnresolvedFailuresAcrossSpecifiedRounds(t *testing.T) {
	for _, baselineType := range []ebsv1.BuildType{ebsv1.BuildTypeFull, ebsv1.BuildTypeIncremental} {
		t.Run(string(baselineType), func(t *testing.T) {
			api := newFakeAPI()
			api.storeBuild(unresolvedIncremental("specified-2"))
			commits := map[string]string{}
			for _, repo := range []string{
				"unresolved", "fixed", "failed-again", "siblings", "discovery", "mixed", "new-failure", "changed", "install",
				"unsupported", "now-unsupported", "unsupported-changed",
			} {
				commits[repo] = "same"
			}
			api.storeSnapshot(snapshotWithCommits("specified-2", commits))
			commits["changed"] = "new"
			commits["unsupported-changed"] = "new"
			api.storeSnapshot(snapshotWithCommits("build-a", commits))
			seedBaselineRound(api, "normal", baselineType, "must-not-read", ebsv1.SpecResults{
				"unresolved/a.spec":      {Status: ebsv1.SpecPrepareFailed},
				"fixed/a.spec":           {Status: ebsv1.SpecBuildFailed},
				"failed-again/a.spec":    {Status: ebsv1.SpecBuildFailed},
				"siblings/a.spec":        {Status: ebsv1.SpecBuildFailed},
				"siblings/b.spec":        {Status: ebsv1.SpecBuildFailed},
				"discovery/":             {Status: ebsv1.SpecPrepareFailed},
				"removed/a.spec":         {Status: ebsv1.SpecBuildFailed},
				"changed/a.spec":         {Status: ebsv1.SpecBuildFailed},
				"unsupported/a.spec":     {Status: ebsv1.SpecArchUnsupported},
				"now-unsupported/a.spec": {Status: ebsv1.SpecBuildFailed},
				"install/a.spec":         {Status: ebsv1.SpecBuildFailed},
			})
			seedBaselineRound(api, "specified-1", ebsv1.BuildTypeSpecified, "normal", ebsv1.SpecResults{
				"fixed/a.spec":        {Status: ebsv1.SpecSucceeded},
				"failed-again/a.spec": {Status: ebsv1.SpecSucceeded},
				"siblings/a.spec":     {Status: ebsv1.SpecSucceeded},
				"discovery/a.spec":    {Status: ebsv1.SpecSucceeded},
				"changed/a.spec":      {Status: ebsv1.SpecSucceeded},
			})
			seedBaselineRound(api, "specified-2", ebsv1.BuildTypeSpecified, "specified-1", ebsv1.SpecResults{
				"mixed/":                     {Status: ebsv1.SpecPrepareFailed},
				"mixed/a.spec":               {Status: ebsv1.SpecSucceeded},
				"mixed/b.spec":               {Status: ebsv1.SpecBuildFailed},
				"failed-again/a.spec":        {Status: ebsv1.SpecBuildFailed},
				"new-failure/a.spec":         {Status: ebsv1.SpecRpmDependsMissing},
				"install/a.spec":             {Status: ebsv1.SpecInstallFailed},
				"now-unsupported/a.spec":     {Status: ebsv1.SpecArchUnsupported},
				"unsupported-changed/a.spec": {Status: ebsv1.SpecArchUnsupported},
				"siblings/c.spec":            {Status: ebsv1.SpecArchUnsupported},
				"siblings/b.spec":            {Status: ebsv1.SpecSkipped},
				"siblings/d.spec":            {Status: ebsv1.SpecSkipped},
			})
			c := newTestController(t, api, newTestClock())
			if _, err := c.sync(context.Background(), "project-a/build-a"); err != nil {
				t.Fatal(err)
			}
			want := []string{
				"changed", "failed-again/a.spec", "mixed", "new-failure/a.spec",
				"siblings/b.spec", "unresolved/a.spec", "unsupported-changed",
			}
			stored := api.build("project-a", "build-a")
			if !slices.Equal(stored.Spec.Packages, want) || stored.Status.Phase != ebsv1.BuildPrepared {
				t.Fatalf("packages=%v phase=%s, want %v Prepared", stored.Spec.Packages, stored.Status.Phase, want)
			}
			for _, name := range []string{"specified-2", "specified-1", "normal"} {
				if api.CallCount("GetBuild project-a/"+name) != 1 || api.CallCount("GetBuildInfo project-a/"+name) != 1 {
					t.Fatalf("history must be read once per round: %v", api.Calls())
				}
			}
			if api.CallCount("GetBuild project-a/must-not-read") != 0 || api.CallCount("GetSnapshot project-a/normal") != 0 {
				t.Fatalf("read beyond history boundary: %v", api.Calls())
			}
		})
	}
}

func TestIncrementalSpecifiedHistoryErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*fakeAPI)
		permanent bool
	}{
		{name: "missing Build", permanent: true, setup: func(api *fakeAPI) { delete(api.builds, key("project-a", "normal")) }},
		{name: "missing BuildInfo", permanent: true, setup: func(api *fakeAPI) {
			api.hooks.getBuildInfo = func(project, name string) (*ebsv1.BuildInfo, error) {
				if name == "normal" {
					return nil, apierrors.NewNotFound(buildInfosResource, name)
				}
				return api.buildInfo(project, name), nil
			}
		}},
		{name: "Build read unavailable", setup: func(api *fakeAPI) {
			api.hooks.getBuild = func(project, name string) (*ebsv1.Build, error) {
				if name == "normal" {
					return nil, apierrors.NewServiceUnavailable("temporary")
				}
				return api.build(project, name), nil
			}
		}},
		{name: "BuildInfo read unavailable", setup: func(api *fakeAPI) {
			api.hooks.getBuildInfo = func(project, name string) (*ebsv1.BuildInfo, error) {
				return nil, apierrors.NewServiceUnavailable("temporary")
			}
		}},
		{name: "incomplete BuildInfo", permanent: true, setup: func(api *fakeAPI) {
			info := api.buildInfo("project-a", "normal")
			info.Status.Phase = ebsv1.BuildInfoProcessing
			api.storeBuildInfo(info)
		}},
		{name: "cycle", permanent: true, setup: func(api *fakeAPI) {
			seedBaselineRound(api, "normal", ebsv1.BuildTypeSpecified, "specified", nil)
		}},
		{name: "current Build cycle", permanent: true, setup: func(api *fakeAPI) {
			seedBaselineRound(api, "normal", ebsv1.BuildTypeSpecified, "build-a", nil)
		}},
		{name: "unresolved reference", permanent: true, setup: func(api *fakeAPI) {
			build := api.build("project-a", "specified")
			build.Status.BaseBuildRef = nil
			api.storeBuild(build)
		}},
		{name: "invalid baseline type", permanent: true, setup: func(api *fakeAPI) {
			seedBaselineRound(api, "normal", ebsv1.BuildTypeSingle, "", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI()
			api.storeBuild(unresolvedIncremental("specified"))
			api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"a": "same"}))
			api.storeSnapshot(snapshotWithCommits("specified", map[string]string{"a": "same"}))
			seedBaselineRound(api, "specified", ebsv1.BuildTypeSpecified, "normal", nil)
			seedBaselineRound(api, "normal", ebsv1.BuildTypeFull, "", nil)
			tc.setup(api)
			c := newTestController(t, api, newTestClock())
			if _, err := c.sync(context.Background(), "project-a/build-a"); err == nil || controller.IsPermanent(err) != tc.permanent {
				t.Fatalf("error=%v, want permanent=%t", err, tc.permanent)
			}
			for _, call := range api.Calls() {
				if strings.HasPrefix(call, "UpdateBuild") || strings.HasPrefix(call, "CreateRpmRepo") {
					t.Fatalf("incomplete history must not advance Build: %v", api.Calls())
				}
			}
		})
	}
}

func TestIncrementalSpecifiedWithoutEarlierBaseline(t *testing.T) {
	api := newFakeAPI()
	api.storeBuild(unresolvedIncremental("specified"))
	seedBaselineRound(api, "specified", ebsv1.BuildTypeSpecified, "", ebsv1.SpecResults{
		"a/a.spec": {Status: ebsv1.SpecBuildFailed},
	})
	api.storeSnapshot(snapshotWithCommits("build-a", map[string]string{"a": "same"}))
	api.storeSnapshot(snapshotWithCommits("specified", map[string]string{"a": "same"}))
	c := newTestController(t, api, newTestClock())
	if _, err := c.sync(context.Background(), "project-a/build-a"); err != nil {
		t.Fatal(err)
	}
	if got := api.build("project-a", "build-a").Spec.Packages; !slices.Equal(got, []string{"a/a.spec"}) {
		t.Fatalf("packages=%v, want [a/a.spec]", got)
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

func TestIncrementalUpdateUnknownConfirmsSpecSeeds(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(map[bool]string{false: "not applied", true: "applied"}[applied], func(t *testing.T) {
			api := newFakeAPI()
			build := unresolvedIncremental("base")
			build.Spec.Packages = []string{"kernel"}
			api.storeBuild(build)
			seedBaselineRound(api, "base", ebsv1.BuildTypeFull, "", ebsv1.SpecResults{
				"kernel/kernel.spec":      {Status: ebsv1.SpecSucceeded},
				"kernel/haoc-kernel.spec": {Status: ebsv1.SpecBuildFailed},
			})
			for _, name := range []string{"base", "build-a"} {
				api.storeSnapshot(snapshotWithCommits(name, map[string]string{"kernel": "same"}))
			}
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
			stored := api.build("project-a", "build-a")
			if applied {
				if !slices.Equal(stored.Spec.Packages, []string{"kernel/haoc-kernel.spec"}) ||
					stored.Status.Phase != ebsv1.BuildPrepared || result != (controller.ReconcileResult{}) {
					t.Fatalf("applied write was not confirmed: result=%+v", result)
				}
			} else if result.RequeueAfter != conflictRequeueDelay || stored.Status.Phase != ebsv1.BuildPending ||
				api.CallCount("CreateRpmRepo ") != 0 {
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
