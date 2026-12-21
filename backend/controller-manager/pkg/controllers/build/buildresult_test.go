package build

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/source"
	ebsv1 "ebs-api/ebs/v1"
)

func storedResult(build *ebsv1.Build, results map[string]ebsv1.SpecResultPhase) *ebsv1.BuildResult {
	return &ebsv1.BuildResult{
		ObjectMeta: metav1.ObjectMeta{Name: build.Name, Namespace: build.Namespace, UID: "result-uid", ResourceVersion: "2",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(build, ebsv1.SchemeGroupVersion.WithKind("Build"))}},
		Status: ebsv1.BuildResultStatus{SpecResults: maps.Clone(results)},
	}
}

func TestMergeSpecResults(t *testing.T) {
	base := storedResult(newBuild("project-a", "previous", "full", nil), map[string]ebsv1.SpecResultPhase{
		"a/a.spec": ebsv1.SpecBuildFailed, "a/b.spec": ebsv1.SpecSucceeded, "b/": ebsv1.SpecPrepareFailed,
		"b/old.spec": ebsv1.SpecInstallFailed, "removed/file.spec": ebsv1.SpecSucceeded,
	})
	snapshot := snapshotWithCommits("current", map[string]string{"a": "1", "b": "2"})
	current := ebsv1.SpecResults{"a/a.spec": {Status: ebsv1.SpecSkipped}, "b/new.spec": {Status: ebsv1.SpecSucceeded}}
	want := map[string]ebsv1.SpecResultPhase{"a/a.spec": ebsv1.SpecBuildFailed, "a/b.spec": ebsv1.SpecSucceeded,
		"b/new.spec": ebsv1.SpecSucceeded, "b/old.spec": ebsv1.SpecInstallFailed}
	got, err := mergeSpecResults(base, snapshot, []string{"a/a.spec"}, current)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("partial result %v: %v", got, err)
	}
	delete(want, "a/b.spec")
	current["b/"] = ebsv1.SpecResult{Status: ebsv1.SpecPrepareFailed}
	want["b/"] = ebsv1.SpecPrepareFailed
	got, err = mergeSpecResults(base, snapshot, []string{"a", "b"}, current)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("whole repository result %v: %v", got, err)
	}
	if len(base.Status.SpecResults) != 5 {
		t.Fatal("baseline modified")
	}
}

func TestResultBaselinePreflight(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"empty", ReasonBuildResultMissing}, {"missing build", ReasonBuildResultMissing}, {"missing result", ReasonBuildResultMissing},
		{"wrong arch", ReasonBuildResultInvalid}, {"wrong owner", ReasonBuildResultInvalid}, {"deleting", ReasonBuildResultInvalid},
		{"route 404", ""}, {"timeout", ""}, {"forbidden", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI()
			seedIncrementalHistory(f)
			b := withBaseBuildRefName(newBuild("project-a", "build-a", ebsv1.BuildTypeSpecified, []string{"gcc"}), "build-prev")
			k, previous := key(b.Namespace, b.Name), key(b.Namespace, b.Status.BaseBuildRef.Name)
			delete(f.snapshots, k)
			f.builds[k] = b
			switch tc.name {
			case "empty":
				b.Status.BaseBuildRef.Name = ""
			case "missing build":
				delete(f.builds, previous)
			case "missing result":
				delete(f.buildResults, previous)
			case "wrong arch":
				f.builds[previous].Spec.Arch = "other"
			case "wrong owner":
				f.buildResults[previous].OwnerReferences[0].UID = "other"
			case "deleting":
				now := metav1.Now()
				f.builds[previous].DeletionTimestamp = &now
			default:
				f.hooks.getBuildResult = func(_, name string, metadataOnly bool) (*ebsv1.BuildResult, error) {
					if !metadataOnly {
						t.Fatal("preflight read complete result")
					}
					switch tc.name {
					case "route 404":
						return nil, apierrors.NewNotFound(source.BuildResultsGVR.GroupResource(), "")
					case "forbidden":
						return nil, apierrors.NewForbidden(source.BuildResultsGVR.GroupResource(), name, errors.New("forbidden"))
					default:
						return nil, context.DeadlineExceeded
					}
				}
			}
			_, err := newTestController(t, f, newTestClock()).sync(context.Background(), k)
			got := f.builds[k]
			if err == nil || f.CallCount("GetSnapshot")+f.CallCount("Create") != 0 {
				t.Fatalf("err=%v calls=%v", err, f.Calls())
			}
			if tc.reason == "" {
				if got.Status.Phase != ebsv1.BuildPending || f.CallCount("UpdateBuildStatus") != 0 || controller.IsPermanent(err) != (tc.name == "forbidden") {
					t.Fatalf("read failure %v: %+v", err, got.Status)
				}
				return
			}
			cond := findCondition(t, got.Status.Conditions, ConditionBuildSucceed)
			if got.Status.Phase != ebsv1.BuildFailed || got.Status.Stage != "" || !got.Status.StartTime.IsZero() || got.Status.EndTime.IsZero() ||
				len(got.Status.Conditions) != 1 || cond.Status != metav1.ConditionFalse || cond.Reason != tc.reason || f.CallCount("UpdateBuildStatus") != 1 {
				t.Fatalf("unexpected terminal status: %+v", got.Status)
			}
		})
	}
}

func readyRelease(typ ebsv1.BuildType) (*fakeAPI, *ebsv1.Build) {
	f := newFakeAPI()
	seedIncrementalHistory(f)
	b := withPhaseStage(newBuild("project-a", "build-a", typ, nil), ebsv1.BuildProcessing, ebsv1.BuildStagePublish)
	b.Status.BaseBuildRef = &ebsv1.BaseBuildRef{Name: "build-prev"}
	f.builds[key(b.Namespace, b.Name)] = b
	f.storeRpmRepo(&ebsv1.RpmRepo{ObjectMeta: metav1.ObjectMeta{Name: b.Name, Namespace: b.Namespace}, Status: ebsv1.RpmRepoStatus{Release: &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseReady}}})
	f.storeBuildInfo(newBuildInfoObject(b.Namespace, b.Name, ebsv1.BuildInfoCompleted, nil))
	f.buildResults["project-a/build-prev"].Status.SpecResults["gcc/gcc.spec"] = ebsv1.SpecInstallFailed
	return f, b
}

func TestBuildResultPublication(t *testing.T) {
	for _, typ := range []ebsv1.BuildType{ebsv1.BuildTypeFull, ebsv1.BuildTypeSpecified, ebsv1.BuildTypeIncremental} {
		t.Run(string(typ), func(t *testing.T) {
			f, b := readyRelease(typ)
			k := key(b.Namespace, b.Name)
			want := map[string]ebsv1.SpecResultPhase{}
			switch typ {
			case ebsv1.BuildTypeIncremental:
				want["gcc/gcc.spec"] = ebsv1.SpecInstallFailed
			case ebsv1.BuildTypeSpecified:
				b.Spec.Packages = []string{"gcc/other.spec"}
				f.buildInfos[k].Status.SpecResults = ebsv1.SpecResults{"gcc/other.spec": {Status: ebsv1.SpecBuildFailed}}
				want["gcc/gcc.spec"] = ebsv1.SpecInstallFailed
				want["gcc/other.spec"] = ebsv1.SpecBuildFailed
			}
			// Lose the status race after creation. A fresh controller must verify and reuse the result.
			f.hooks.updateStatus = func(*ebsv1.Build) (*ebsv1.Build, error) {
				if f.buildResults[k] == nil {
					t.Fatal("status written before result")
				}
				return nil, &clientpkg.WriteError{Outcome: clientpkg.WriteRejected, StatusCode: 409, Err: errors.New("conflict")}
			}
			if res, err := newTestController(t, f, newTestClock()).sync(context.Background(), k); err != nil || res.RequeueAfter == 0 {
				t.Fatalf("status conflict: %v %v", res, err)
			}
			f.hooks.updateStatus = nil
			if _, err := newTestController(t, f, newTestClock()).sync(context.Background(), k); err != nil {
				t.Fatal(err)
			}
			result := f.buildResults[k]
			if f.builds[k].Status.Phase != ebsv1.BuildSuccess || !ownedResult(result, b) || result.Status.SpecResults == nil ||
				!maps.Equal(result.Status.SpecResults, want) || f.CallCount("CreateBuildResult") != 1 {
				t.Fatalf("result %+v calls %v", result, f.Calls())
			}
			if f.CallCount("GetBuildInfo project-a/build-prev") != 0 || f.CallCount("GetProject") != 0 ||
				typ == ebsv1.BuildTypeFull && f.CallCount("GetBuildResult project-a/build-prev") != 0 {
				t.Fatal(f.Calls())
			}
		})
	}
}

func TestResultWriteConfirmation(t *testing.T) {
	for _, mode := range []string{"unknown", "already exists", "missing", "read failed", "conflicting content", "wrong owner", "too large", "nonterminal", "missing baseline", "aborted"} {
		t.Run(mode, func(t *testing.T) {
			f, b := readyRelease(ebsv1.BuildTypeIncremental)
			k := key(b.Namespace, b.Name)
			switch mode {
			case "wrong owner", "conflicting content":
				f.buildResults[k] = storedResult(b, map[string]ebsv1.SpecResultPhase{})
				if mode == "wrong owner" {
					f.buildResults[k].Status.SpecResults["gcc/gcc.spec"] = ebsv1.SpecInstallFailed
					f.buildResults[k].OwnerReferences[0].UID = "foreign"
				}
			case "nonterminal":
				f.buildInfos[k].Status.SpecResults = ebsv1.SpecResults{"gcc/gcc.spec": {Status: ebsv1.SpecRunning}}
			case "missing baseline":
				delete(f.buildResults, "project-a/build-prev")
			case "aborted":
				f.hooks.getBuildInfo = func(project, name string) (*ebsv1.BuildInfo, error) {
					f.builds[k].Status.Phase = ebsv1.BuildAborted
					return f.buildInfos[k], nil
				}
			default:
				f.hooks.createBuildResult = func(request *ebsv1.BuildResult) (*ebsv1.BuildResult, error) {
					switch mode {
					case "unknown", "already exists":
						f.buildResults[k] = storedResult(b, request.Status.SpecResults)
					case "read failed":
						f.hooks.getBuildResult = func(string, string, bool) (*ebsv1.BuildResult, error) { return nil, context.DeadlineExceeded }
					case "too large":
						return nil, &clientpkg.WriteError{Outcome: clientpkg.WriteRejected, StatusCode: 413, Err: errors.New("too large")}
					}
					if mode == "already exists" {
						return nil, &clientpkg.WriteError{Outcome: clientpkg.WriteRejected, StatusCode: 409, Err: apierrors.NewAlreadyExists(source.BuildResultsGVR.GroupResource(), b.Name)}
					}
					return nil, unknownWrite("create", source.BuildResultsGVR, context.DeadlineExceeded)
				}
			}
			res, err := newTestController(t, f, newTestClock()).sync(context.Background(), k)
			if f.CallCount("CreateBuildResult") > 1 || len(f.cleanupWrites) != 0 {
				t.Fatal(f.Calls())
			}
			switch mode {
			case "unknown", "already exists":
				if err != nil || f.builds[k].Status.Phase != ebsv1.BuildSuccess || f.CallCount("GetBuildResult "+k) != 2 {
					t.Fatalf("confirmation %v %v", err, f.Calls())
				}
				return
			case "missing":
				if err != nil || res.RequeueAfter != time.Second {
					t.Fatalf("expected delayed retry %v %v", res, err)
				}
			case "read failed":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("confirmation: %v", err)
				}
			case "aborted":
				if err != nil || f.CallCount("CreateBuildResult") != 0 || f.CallCount("UpdateBuildStatus") != 0 {
					t.Fatal(err, f.Calls())
				}
				return
			default:
				if !controller.IsPermanent(err) || mode != "too large" && f.CallCount("CreateBuildResult") != 0 {
					t.Fatalf("conflict: %v %v", err, f.Calls())
				}
			}
			if f.builds[k].Status.Phase != ebsv1.BuildProcessing || f.CallCount("UpdateBuildStatus") != 0 {
				t.Fatal(f.Calls())
			}
		})
	}
}
