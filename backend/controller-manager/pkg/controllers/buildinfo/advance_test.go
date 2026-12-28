package buildinfo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"controller-manager/pkg/controllers/buildinfo/rpmver"
	"controller-manager/pkg/controllers/buildinfo/specparse"
	ebsv1 "ebs-api/ebs/v1"
)

// seedProcessingRound seeds the objects every Processing advance round needs:
// active project, processing build, build resource, build conf, the given BuildInfo, a one-repo snapshot and a held
// RpmRepo. depends feeds the Processing assembly cache (no git) and sources the metadata cache (URL match, no
// download). Returns the stored BuildInfo (server-assigned UID).
func seedProcessingRound(
	client *fakeClient,
	c *Controller,
	bi *ebsv1.BuildInfo,
	depends map[string]specparse.SpecDepend,
	sources *rpmver.RpmMetaSources,
) *ebsv1.BuildInfo {
	key := testNS + "/" + testBuild
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	client.SetBuildResourceContent(testBuildResourceContent())
	seeded := client.SeedBuildInfo(bi)
	client.SeedSnapshot(testSnapshotObj(repoEntry{name: "repo1", cloneURL: gitURL1, commitID: "1111111111111111111111111111111111111111", declare: true}))
	client.SeedRpmRepo(testRpmRepoObj(testRepoURL))
	c.specDependsCache.Set(key, depends)
	c.rpmMetaSources.Set(key, sources)
	return seeded
}

// dependEntry renders one cached assembly view entry for repo1.
func dependEntry(spec string) specparse.SpecDepend {
	return specparse.SpecDepend{RepoName: "repo1", SpecName: spec, SpecFileName: spec + ".spec", Version: "1.0"}
}

// seedJobAt seeds an identity-complete Job with an explicit creation time and returns the stored copy (server-assigned
// UID).
func seedJobAt(
	client *fakeClient,
	bi *ebsv1.BuildInfo,
	spec string,
	generation int64,
	phase ebsv1.JobPhase,
	at time.Time,
) *ebsv1.Job {
	job := testJobObj(bi, spec, generation, phase)
	job.CreationTimestamp = metav1.NewTime(at)
	return client.SeedJob(job)
}

// Job result backfill and phase mapping.

func TestAdvanceBackfillMultiGeneration(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, dcgStateAB())
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		"b": {},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"),
	}, testSources())
	// The latest generation Failed, so the rebuild fails and the count rises to 2.
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)
	seedJobAt(client, seeded, "a", 2, ebsv1.JobFailed, testStart.Add(time.Minute))
	// Out-of-build-set Jobs are ignored by the scoped grouping.
	seedJobAt(client, seeded, "ghost", 1, ebsv1.JobSucceeded, testStart.Add(2*time.Minute))

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	a := persisted.Status.SpecResults.Entry("a")
	if a.Status != ebsv1.SpecBuildFailed || a.DispatchCount != 2 {
		t.Fatalf("specResults[a] = %+v, want Failed with floor count 2", a)
	}
	if want := jobNameFor(string(seeded.UID), "a", 2); !strings.Contains(a.Message, want) {
		t.Fatalf("specResults[a] condition = %+v, want generation-2 job %q", a, want)
	}
	if _, ok := persisted.Status.SpecResults.Lookup("ghost"); ok {
		t.Fatalf("out-of-scope job leaked into specResults: %v", persisted.Status.SpecResults)
	}
	// A failed upstream allows b to dispatch without waiting for its output.
	b := persisted.Status.SpecResults.Entry("b")
	if b.DispatchCount != 1 {
		t.Fatalf("specResults[b] = %+v, want dispatched (gen 1)", b)
	}
}

func TestResourceConfigPauseStillBackfillsJobs(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{
		"a": {Version: "1.0"},
		"b": {Version: "1.0"},
	})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		"b": {Status: ebsv1.SpecPrepared},
	})
	upsertCondition(&bi.Status.Conditions, ConditionResourceConfigUnavailable,
		ReasonResourceConfigMissing, "build-resource Config not found; waiting for configuration recovery")
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"),
	}, testSources())
	client.SetBuildResourceContent(nil)
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)

	result, err := c.reconcile(context.Background(), testNS+"/"+testBuild)
	if err != nil || result.RequeueAfter != 5*time.Second {
		t.Fatalf("reconcile() = %+v, %v, want retry after 5s", result, err)
	}
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	requireCondition(t, persisted.Status.Conditions, ConditionResourceConfigUnavailable, ReasonResourceConfigMissing)
	if ss := persisted.Status.SpecResults.Entry("a"); ss.Status != ebsv1.SpecSucceeded {
		t.Fatalf("specResults[a] = %+v, want completed Job backfill", ss)
	}
	if ss := persisted.Status.SpecResults.Entry("b"); ss.Status != ebsv1.SpecPrepared || ss.DispatchCount != 0 {
		t.Fatalf("specResults[b] = %+v, want undispatched Prepared entry", ss)
	}

	client.SetBuildResourceContent(testBuildResourceContent())
	reconcileOnce(t, c)
	persisted = getBuildInfo(t, client)
	if findCondition(persisted.Status.Conditions, ConditionResourceConfigUnavailable) != nil {
		t.Fatal("configuration recovery retained the pause condition")
	}
	if ss := persisted.Status.SpecResults.Entry("b"); ss.DispatchCount != 1 {
		t.Fatalf("specResults[b] = %+v, want dispatch after recovery", ss)
	}
	if got := len(listJobs(t, client)); got != 2 {
		t.Fatalf("jobs = %d, want existing a and newly dispatched b", got)
	}
}

func TestAdvanceBackfillUnknownPhaseSkipped(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{"a": dependEntry("a")}, testSources())
	seedJobAt(client, seeded, "a", 1, ebsv1.JobPhase("Phasing"), testStart)

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	a := persisted.Status.SpecResults.Entry("a")
	if a.Status != ebsv1.SpecRunning {
		t.Fatalf("specResults[a].Status = %q, want Running (unknown phase unmapped)", a.Status)
	}
}

func TestAdvanceBackfillJobAborted(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{"a": dependEntry("a")}, testSources())
	seedJobAt(client, seeded, "a", 1, ebsv1.JobAborted, testStart)

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	a := persisted.Status.SpecResults.Entry("a")
	if a.Status != ebsv1.SpecBuildFailed {
		t.Fatalf("specResults[a].Status = %q, want Failed (Aborted treated as Failed)", a.Status)
	}
	if !strings.Contains(a.Message, "aborted") {
		t.Fatalf("aborted Job diagnostic = %q", a.Message)
	}
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
}

// Install result backfill and runtime edges.

func TestAdvanceInstallBackfillBranches(t *testing.T) {
	t.Run("structured install result marks succeeded", func(t *testing.T) {
		c, client, _, _ := newTestController(t)
		bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
		client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
		bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
			"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		})
		seeded := seedProcessingRound(
			client,
			c,
			bi,
			map[string]specparse.SpecDepend{"a": dependEntry("a")},
			testSources(),
		)
		seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)

		reconcileOnce(t, c)

		persisted := getBuildInfo(t, client)
		if got := persisted.Status.SpecResults.Entry("a").Status; got != ebsv1.SpecSucceeded {
			t.Fatalf("install status = %q, want Succeeded", got)
		}
		requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	})

	t.Run("missing script result is not success", func(t *testing.T) {
		c, client, _, _ := newTestController(t)
		bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
		client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
		bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
			"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		})
		seeded := seedProcessingRound(
			client,
			c,
			bi,
			map[string]specparse.SpecDepend{"a": dependEntry("a")},
			testSources(),
		)
		job := testJobObj(seeded, "a", 1, ebsv1.JobSucceeded)
		job.CreationTimestamp = metav1.NewTime(testStart)
		job.Status.Message = "build ok"
		job.Status.Result = nil
		client.SeedJob(job)

		reconcileOnce(t, c)

		persisted := getBuildInfo(t, client)
		a := persisted.Status.SpecResults.Entry("a")
		if a.Status != ebsv1.SpecBuildFailed {
			t.Fatalf("script result = %q, want BuildFailed", a.Status)
		}
		requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	})

	t.Run("missing deps fail install and append runtime edges", func(t *testing.T) {
		c, client, _, _ := newTestController(t)
		bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
		client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{
			"a": {Version: "1.0-1"},
			"b": {Version: "1.0-1"},
		})
		bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
			"a": {},
			"b": {
				Status:        ebsv1.SpecSucceeded,
				DispatchCount: 1,
				MissingDeps: map[string]ebsv1.MissingDep{
					"a": {NeededBy: "old", VersionRequests: ebsv1.VersionConstraint{GE: "1.0"}},
				},
			},
		})
		seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
			"a": dependEntry("a"), "b": dependEntry("b"),
		}, testSources(testRpm("a", "a", "1.0")))
		job := testJobObj(seeded, "b", 1, ebsv1.JobSucceeded)
		job.CreationTimestamp = metav1.NewTime(testStart)
		job.Status.Result = &ebsv1.JobResult{
			Status: ebsv1.JobResultInstallFailed,
			MissingDeps: map[string]ebsv1.MissingDep{
				"a": {NeededBy: "new", VersionRequests: ebsv1.VersionConstraint{GE: "1.0"}},
			},
		}
		client.SeedJob(job)

		reconcileOnce(t, c)

		persisted := getBuildInfo(t, client)
		requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
		b := persisted.Status.SpecResults.Entry("b")
		if b.Status != ebsv1.SpecInstallFailed {
			t.Fatalf("install status = %q, want Failed", b.Status)
		}
		if got := b.MissingDeps["a"]; got.NeededBy != "new" || got.VersionRequests.GE != "1.0" {
			t.Fatalf("missingDeps[a] = %+v, want the latest Job result", got)
		}
		if b.Message != "job "+job.Name+" install check failed" {
			t.Fatalf("install diagnostic = %q", b.Message)
		}
		// Provider a is non-terminal; persist the new edge before dispatch.
		if _, ok := testGraph(t, client, persisted).Status.Nodes["b"].InstallInDep["a"]; !ok {
			t.Fatalf("dcg[b].InstallInDep = %v, want runtime edge on a", testGraph(t, client, persisted).Status.Nodes["b"].InstallInDep)
		}
		a := persisted.Status.SpecResults.Entry("a")
		if a.DispatchCount != 1 {
			t.Fatalf("specResults[a] = %+v, want dispatched (gen 1)", a)
		}
	})
}

// Dispatch gates.

func TestAdvanceGatePublishConfirmation(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, dcgStateAB())
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		"b": {},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"),
	}, testSources())
	a1 := seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)

	// b waits until the successful upstream Job appears in sourceJobNames.
	reconcileOnce(t, c)
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	if got := persisted.Status.SpecResults.Entry("a").Status; got != ebsv1.SpecSucceeded {
		t.Fatalf("specResults[a].Status = %q, want Succeeded", got)
	}
	if got := persisted.Status.SpecResults.Entry("b").DispatchCount; got != 0 {
		t.Fatalf("specResults[b].DispatchCount = %d, want 0 (publish gate)", got)
	}
	if got := len(listJobs(t, client)); got != 1 {
		t.Fatalf("jobs = %d, want 1", got)
	}

	// Round 2: the upstream Job is published — b dispatches.
	repo := testRpmRepoObj(testRepoURL)
	repo.Status.Repository.SourceJobNames = []string{a1.Name}
	client.SeedRpmRepo(repo)
	reconcileOnce(t, c)

	persisted = getBuildInfo(t, client)
	b := persisted.Status.SpecResults.Entry("b")
	if b.DispatchCount != 1 {
		t.Fatalf("specResults[b] = %+v, want dispatched after publish", b)
	}
}

func TestMissingDependenciesCancelDownstreamRebuild(t *testing.T) {
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRpmDependsMissing},
		"b": {Status: ebsv1.SpecSucceeded, DispatchCount: 1},
	})
	round := &reconcileRound{current: bi}
	dcg := NewDcgDict(graphWith(edge{"a", "b"}, edge{"b", "a"}))
	if !dcg.IsCycleNode("b") || effectiveRequired(dcg, round, "b") != 1 {
		t.Fatal("missing dependencies must cancel the downstream rebuild")
	}
	if !upstreamsReady(dcg, round, "b", round.specResult("b"), nil) {
		t.Fatal("missing dependencies must count as a failed terminal upstream")
	}
	bi.Status.SpecResults.Set("a", ebsv1.SpecResult{Status: ebsv1.SpecSucceeded, DispatchCount: 1})
	if effectiveRequired(dcg, round, "b") != 2 || effectiveRequired(nil, round, "b") != 1 {
		t.Fatal("only cycle nodes with no failed upstream require a rebuild")
	}
}

func TestUpstreamFailureOnlyRelaxesRebuildConsistency(t *testing.T) {
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecSucceeded, DispatchCount: 1},
		"b": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		"c": {},
	})
	round := &reconcileRound{current: bi}
	dcg := NewDcgDict(graphWith(edge{"a", "a"}, edge{"a", "c"}, edge{"b", "c"}))
	dcg.AddInstallEdge("c", "a", ebsv1.VersionConstraint{})
	published := map[string]bool{"a": true}
	ready := func() bool { return upstreamsReady(dcg, round, "c", round.specResult("c"), published) }
	if ready() {
		t.Fatal("running upstream must block dispatch")
	}
	bi.Status.SpecResults.Set("b", ebsv1.SpecResult{Status: ebsv1.SpecBuildFailed})
	if !ready() {
		t.Fatal("failed upstream must waive the wait for a second dispatch of a")
	}
	delete(published, "a")
	if ready() {
		t.Fatal("failure must not waive publication of successful upstreams")
	}
	published["a"], published["b"] = true, true
	bi.Status.SpecResults.Set("b", ebsv1.SpecResult{Status: ebsv1.SpecSucceeded, DispatchCount: 1})
	if ready() {
		t.Fatal("without failure the cycle upstream must complete both dispatches")
	}
}

func TestAdvanceGateRebuildConsistencyCycle(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	// Cycle a<->b with a as the break point: both require 2 dispatches.
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{
		"a": {
			Version:        "1.0-1",
			OutDep:         []string{"b"},
			InDep:          map[string]ebsv1.VersionConstraint{"b": {}},
			BootstrapBreak: true,
		},
		"b": {Version: "1.0-1", OutDep: []string{"a"}, InDep: map[string]ebsv1.VersionConstraint{"a": {}}},
	})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecSucceeded, DispatchCount: 1},
		"b": {Status: ebsv1.SpecSucceeded, DispatchCount: 1},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"),
	}, testSources())
	a1 := seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)
	b1 := seedJobAt(client, seeded, "b", 1, ebsv1.JobSucceeded, testStart.Add(time.Minute))
	publish := func(uids ...string) {
		repo := testRpmRepoObj(testRepoURL)
		repo.Status.Repository.SourceJobNames = uids
		client.SeedRpmRepo(repo)
	}
	publish(a1.Name)

	// Round 1: a's second dispatch is publish-gated on b; b's second dispatch is rebuild-consistency-gated on a (upstream
	// below its effective required).
	reconcileOnce(t, c)
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	if got := persisted.Status.SpecResults.Entry("a").DispatchCount; got != 1 {
		t.Fatalf("round1 specResults[a].DispatchCount = %d, want 1 (gate 2 blocks the rebuild)", got)
	}
	if got := persisted.Status.SpecResults.Entry("b").DispatchCount; got != 1 {
		t.Fatalf("round1 specResults[b].DispatchCount = %d, want 1 (gate 1 blocks the rebuild)", got)
	}
	if got := len(listJobs(t, client)); got != 2 {
		t.Fatalf("round1 jobs = %d, want 2", got)
	}

	// Round 2: b published — a rebuilds (the break point skips gate 1). b then passes gate 1 (a Succeeded at count 2) and
	// gate 2 (the round-start List still holds a's published generation-1 Job; the generation-2 Job was created after the
	// List) — the cycle completes at the required counts.
	publish(a1.Name, b1.Name)
	reconcileOnce(t, c)
	persisted = getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	if got := persisted.Status.SpecResults.Entry("a").DispatchCount; got != 2 {
		t.Fatalf("round2 specResults[a].DispatchCount = %d, want 2", got)
	}
	if got := persisted.Status.SpecResults.Entry("b").DispatchCount; got != 2 {
		t.Fatalf("round2 specResults[b].DispatchCount = %d, want 2", got)
	}
	if got := len(listJobs(t, client)); got != 4 {
		t.Fatalf("round2 jobs = %d, want 4 (two generations each)", got)
	}
}

// Completion checks.

func TestAdvanceCompletionRecordsFailedPackage(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{
		"a": {Version: "1.0-1"},
		"b": {Version: "1.0-1"},
	})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
		"b": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"),
	}, testSources())
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)
	seedJobAt(client, seeded, "b", 1, ebsv1.JobFailed, testStart)

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	if got := persisted.Status.SpecResults.FailedPackages(); len(got) != 1 || got[0] != "repo1" {
		t.Fatalf("failedPackages = %v, want [repo1]", got)
	}
}

func TestAdvanceCompletionExcludesInstallFailedFromFailedPackages(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecInstallFailed, DispatchCount: 1},
	})
	seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{"a": dependEntry("a")}, testSources())

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	if got := persisted.Status.SpecResults.Entry("a").Status; got != ebsv1.SpecInstallFailed {
		t.Fatalf("spec status = %s, want InstallFailed", got)
	}
	if got := persisted.Status.SpecResults.FailedPackages(); len(got) != 0 {
		t.Fatalf("installation failure counted as a failed package: %v", got)
	}
}

// Stop-dispatch convergence.

func TestCloseStoppedResultsRetainsRootCauseInBuildInfo(t *testing.T) {
	for _, phase := range []ebsv1.BuildInfoPhase{ebsv1.BuildInfoPending, ebsv1.BuildInfoProcessing} {
		t.Run(string(phase), func(t *testing.T) {
			c, _, _, _ := newTestController(t)
			bi := testBuildInfoObj(phase)
			bi.Status.SpecResults = ebsv1.SpecResults{
				"repo/a.spec": {SpecName: "a", Status: ebsv1.SpecPrepared, Message: "old diagnostic"},
				"repo/b.spec": {SpecName: "b", Status: ebsv1.SpecSucceeded},
				"repo/c.spec": {Status: ebsv1.SpecPrepareFailed, Message: "parse failed"},
				"repo/d.spec": {Status: ebsv1.SpecPending},
			}
			upsertCondition(&bi.Status.Conditions, ConditionSnapshotUnavailable, ReasonSnapshotNotFound, "snapshot gone")
			build := testBuildObj("single", "repo", "unprepared")
			round := &reconcileRound{current: bi, build: build}
			if err := c.closeStoppedResults(context.Background(), round, bi); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"repo/a.spec", "repo/d.spec"} {
				result := bi.Status.SpecResults[key]
				if result.Status != ebsv1.SpecBuildFailed || result.Message != "dispatch stopped; see BuildInfo conditions" {
					t.Fatalf("stopped spec %s = %+v", key, result)
				}
			}
			if phase == ebsv1.BuildInfoPending {
				result := bi.Status.SpecResults["unprepared/"]
				if result.Status != ebsv1.SpecBuildFailed || result.Message != "dispatch stopped; see BuildInfo conditions" {
					t.Fatalf("stopped repository = %+v", result)
				}
			}
			if bi.Status.SpecResults["repo/b.spec"].Status != ebsv1.SpecSucceeded {
				t.Fatal("completed result changed")
			}
			if result := bi.Status.SpecResults["repo/c.spec"]; result.Status != ebsv1.SpecPrepareFailed || result.Message != "parse failed" {
				t.Fatalf("existing terminal diagnostic changed: %+v", result)
			}
			condition := requireCondition(t, bi.Status.Conditions, ConditionSnapshotUnavailable, ReasonSnapshotNotFound)
			if condition.Message != "snapshot gone" {
				t.Fatalf("stop cause changed: %+v", condition)
			}
		})
	}
}

func TestCloseStoppedResultsPreservesSpecSeedScope(t *testing.T) {
	c, _, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoPending)
	bi.Status.SpecResults = ebsv1.SpecResults{
		"kernel/haoc-kernel.spec": {Status: ebsv1.SpecPrepareFailed, Message: "parse failed"},
	}
	build := testBuildObj("incremental", "kernel/haoc-kernel.spec", "kernel/kernel-rt.spec", "other")
	if err := c.closeStoppedResults(context.Background(), &reconcileRound{current: bi, build: build}, bi); err != nil {
		t.Fatal(err)
	}
	results := bi.Status.SpecResults
	if len(results) != 3 || results["kernel/haoc-kernel.spec"].Status != ebsv1.SpecPrepareFailed ||
		results["kernel/kernel-rt.spec"].Status != ebsv1.SpecBuildFailed || results["other/"].Status != ebsv1.SpecBuildFailed {
		t.Fatalf("unexpected stopped results: %+v", results)
	}
}

func TestConvergeBackfillsCompletedJob(t *testing.T) {
	c, client, _, _ := newTestController(t)
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = "bi-converge-confirm"
	upsertCondition(&bi.Status.Conditions, ConditionRpmRepoUnavailable, ReasonRpmRepoNotFound, "rpmrepo gone")
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := client.SeedBuildInfo(bi)
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	if got := persisted.Status.SpecResults.Entry("a").Status; got != ebsv1.SpecSucceeded {
		t.Fatalf("specResults[a].Status = %q, want Succeeded", got)
	}
	requireCondition(t, persisted.Status.Conditions, ConditionRpmRepoUnavailable, ReasonRpmRepoNotFound)
}

func TestJobsAwaitingTerminalChecksAllCurrentGenerations(t *testing.T) {
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = "current"
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{"a": {}})
	round := &reconcileRound{current: bi}
	older := testJobObj(bi, "a", 1, ebsv1.JobRunning)
	latest := testJobObj(bi, "a", 2, ebsv1.JobSucceeded)
	latest.CreationTimestamp = metav1.NewTime(testStart)
	outside := testJobObj(bi, "outside", 1, ebsv1.JobPending)
	foreign := testJobObj(bi, "a", 1, ebsv1.JobRunning)
	foreign.Name = jobNameFor("previous", "a", 1)
	c := &Controller{}
	if !c.jobsAwaitingTerminal(round, []ebsv1.Job{*older, *latest}) ||
		!c.jobsAwaitingTerminal(round, []ebsv1.Job{*outside, *latest}) {
		t.Fatal("stop must wait for older generations and Jobs outside the backfill scope")
	}
	if c.jobsAwaitingTerminal(round, []ebsv1.Job{*foreign, *latest}) {
		t.Fatal("a Job from a previous BuildInfo must not delay completion")
	}
}

func TestConvergeUnknownPhaseJobWaits(t *testing.T) {
	c, client, _, _ := newTestController(t)
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	upsertCondition(&bi.Status.Conditions, ConditionReleaseUnavailable, ReasonRpmRepoReleaseFailed, "release failed")
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := client.SeedBuildInfo(bi)
	seedJobAt(client, seeded, "a", 1, ebsv1.JobPhase("Phasing"), testStart)

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	requireCondition(t, persisted.Status.Conditions, ConditionReleaseUnavailable, ReasonRpmRepoReleaseFailed)
	if got := persisted.Status.SpecResults.Entry("a").Status; got != ebsv1.SpecRunning {
		t.Fatalf("specResults[a].Status = %q, want Running (unknown phase unmapped)", got)
	}
}

// Escalation after repeated child-resource failures.

func TestReleaseUnavailableStopsDispatch(t *testing.T) {
	c, client, _, _ := newTestController(t)
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := client.SeedBuildInfo(bi)
	repo := testRpmRepoObj(testRepoURL)
	repo.Status.Release = &ebsv1.RpmRepoReleaseStatus{Phase: ebsv1.RpmRepoReleaseFailed}
	client.SeedRpmRepo(repo)
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)

	// The stop marker write and the convergence land in the same round.
	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	requireCondition(t, persisted.Status.Conditions, ConditionReleaseUnavailable, ReasonRpmRepoReleaseFailed)
}

func TestMissingRpmRepoKeepsRetrying(t *testing.T) {
	c, client, _, _ := newTestController(t)
	key := testNS + "/" + testBuild
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	client.SetBuildResourceContent(testBuildResourceContent())
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = "bi-e29"
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := client.SeedBuildInfo(bi)
	client.SeedSnapshot(testSnapshotObj(repoEntry{name: "repo1", cloneURL: gitURL1, commitID: "1111111111111111111111111111111111111111", declare: true}))
	c.specDependsCache.Set(key, map[string]specparse.SpecDepend{"a": dependEntry("a")})
	seedJobAt(client, seeded, "a", 1, ebsv1.JobRunning, testStart)
	// The Build controller may create the RpmRepo later. Repeated 404s must leave the build resumable, even beyond the
	// parse-failure threshold.

	firstWriteCount := 0
	for round := 1; round <= 5; round++ {
		reconcileOnce(t, c)
		persisted := getBuildInfo(t, client)
		requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
		requireCondition(t, persisted.Status.Conditions, ConditionRpmRepoRetrying, ReasonRpmRepoNotFound)
		requireNoCondition(t, persisted.Status.Conditions, ConditionRpmRepoUnavailable)
		if round == 1 {
			firstWriteCount = client.statusWrites
		} else if client.statusWrites != firstWriteCount {
			t.Fatalf("status writes after repeated 404 = %d, want %d", client.statusWrites, firstWriteCount)
		}
	}
	if got := c.counters.Count(counterRpmRepo, key); got != 0 {
		t.Fatalf("parse failure counter = %d, want 0 for missing repo", got)
	}

	// Once the repo arrives, reconciliation resumes and backfills the latest Job without a permanent stop marker.
	client.SeedRpmRepo(testRpmRepoObj(""))
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)
	reconcileOnce(t, c)
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	requireNoCondition(t, persisted.Status.Conditions, ConditionRpmRepoRetrying)
	requireNoCondition(t, persisted.Status.Conditions, ConditionRpmRepoUnavailable)
}

func TestStopConvergenceRecordsFailedAndUnfinishedPackages(t *testing.T) {
	c, client, _, _ := newTestController(t)
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"repo-failed/failed.spec":             {Status: ebsv1.SpecBuildFailed},
		"repo-unfinished/unfinished.spec":     {Status: ebsv1.SpecPrepared},
		"repo-succeeded/succeeded.spec":       {Status: ebsv1.SpecSucceeded},
		"repo-install/install.spec":           {Status: ebsv1.SpecInstallFailed},
		"repo-undispatched/undispatched.spec": {Status: ebsv1.SpecPrepared},
		"parse-failed/":                       {Status: ebsv1.SpecPrepareFailed},
	})
	upsertCondition(
		&bi.Status.Conditions,
		ConditionRpmRepoUnavailable,
		ReasonRpmRepoXMLDownloadFailed,
		"repository unavailable",
	)
	client.SeedBuildInfo(bi)

	reconcileOnce(t, c)
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	want := []string{"parse-failed", "repo-failed", "repo-undispatched", "repo-unfinished"}
	if !slices.Equal(persisted.Status.SpecResults.FailedPackages(), want) {
		t.Fatalf("failedPackages = %v, want %v", persisted.Status.SpecResults.FailedPackages(), want)
	}
}

func TestStopConvergenceFallsBackToSnapshotScope(t *testing.T) {
	c, client, _, _ := newTestController(t)
	project := testProjectObj(ebsv1.ProjectActive)
	project.Spec.PackageRepos = []ebsv1.PackageRepo{{Name: "new-project-repo"}}
	client.SeedProject(project)
	client.SeedBuild(testBuildObj("full"))
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"failed": {Version: "1.0"}})
	upsertCondition(
		&bi.Status.Conditions,
		ConditionRpmRepoUnavailable,
		ReasonRpmRepoXMLDownloadFailed,
		"repository unavailable",
	)
	client.SeedBuildInfo(bi)

	if _, err := c.reconcile(context.Background(), testNS+"/"+testBuild); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reconcile with missing Snapshot = %v, want NotFound", err)
	}
	requirePhase(t, getBuildInfo(t, client), ebsv1.BuildInfoProcessing)
	client.SeedSnapshot(testSnapshotObj(
		repoEntry{name: "repo-a", declare: true},
		repoEntry{name: "repo-b", declare: true},
	))

	reconcileOnce(t, c)
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	if want := []string{"repo-a", "repo-b"}; !slices.Equal(persisted.Status.SpecResults.FailedPackages(), want) {
		t.Fatalf("failedPackages = %v, want conservative %v", persisted.Status.SpecResults.FailedPackages(), want)
	}
	wantFields := []string{"metadata,spec.packageRepos.name", "metadata,spec.packageRepos.name"}
	if !slices.Equal(client.snapshotReadFields, wantFields) {
		t.Fatalf("Snapshot read fields = %v, want %v", client.snapshotReadFields, wantFields)
	}
}

func TestSnapshotUnavailableEscalates(t *testing.T) {
	c, client, _, _ := newTestController(t)
	key := testNS + "/" + testBuild
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": {Version: "1.0-1"}})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := client.SeedBuildInfo(bi)
	client.SeedRpmRepo(testRpmRepoObj(testRepoURL))
	seedJobAt(client, seeded, "a", 1, ebsv1.JobSucceeded, testStart)
	// No Snapshot seeded: 404 counts towards the failure threshold and fails the round below the threshold.

	for round := 1; round <= 2; round++ {
		if _, err := c.reconcile(context.Background(), key); err == nil {
			t.Fatalf("round %d reconcile() error = nil, want the snapshot 404 round failure", round)
		}
		persisted := getBuildInfo(t, client)
		requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
		requireNoCondition(t, persisted.Status.Conditions, ConditionSnapshotUnavailable)
	}

	// Round 3: the threshold escalates; the marker write and the convergence land in the same round.
	reconcileOnce(t, c)
	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoCompleted)
	requireCondition(t, persisted.Status.Conditions, ConditionSnapshotUnavailable, ReasonSnapshotNotFound)
	if got := c.counters.Count(counterSnapshot, key); got != 0 {
		t.Fatalf("snapshot failure counter = %d, want cleared after escalation", got)
	}
}

// Inconsistent status handling.

func TestAdvanceEmptySpecResultsWaits(t *testing.T) {
	c, client, _, _ := newTestController(t)
	client.SeedProject(testProjectObj(ebsv1.ProjectActive))
	client.SeedBuild(testBuildObj("full"))
	client.SeedRpmRepo(testRpmRepoObj(testRepoURL))
	client.SeedBuildInfo(testBuildInfoObj(ebsv1.BuildInfoProcessing))

	reconcileOnce(t, c)

	persisted := getBuildInfo(t, client)
	requirePhase(t, persisted, ebsv1.BuildInfoProcessing)
	if len(persisted.Status.Conditions) != 0 {
		t.Fatalf("conditions = %v, want none while spec status is empty", persisted.Status.Conditions)
	}
	if got := len(listJobs(t, client)); got != 0 {
		t.Fatalf("jobs = %d, want 0", got)
	}
}

func TestDispatchAfterSeedFailure(t *testing.T) {
	for _, tc := range []struct {
		name, kind     string
		expanded, skip bool
	}{
		{"incremental downstream", "incremental", true, true},
		{"specified downstream", "specified", true, true},
		{"independent seed", "specified", false, false},
		{"legacy graph", "incremental", false, false},
		{"full uses available RPM", "full", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, client, _, _ := newTestController(t)
			bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
			nodes := dcgStateAB()
			b := nodes["b"]
			if tc.expanded {
				b.TriggerSeeds = []string{"a"}
				nodes["b"] = b
			}
			client.SeedBuildGraph(bi, nodes)
			bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
				"a": {Status: ebsv1.SpecBuildFailed, DispatchCount: 1}, "b": {},
			})
			dep := dependEntry("b")
			dep.BuildRequires = map[string]ebsv1.VersionConstraint{"a": {}}
			seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{"a": dependEntry("a"), "b": dep}, testSources(testRpm("a", "a", "1")))
			build := testBuildObj(tc.kind, "repo1/a.spec")
			if tc.name == "independent seed" {
				build.Spec.Packages = append(build.Spec.Packages, "repo1/b.spec")
			}
			client.SeedBuild(build)
			reconcileOnce(t, c)
			got := getBuildInfo(t, client)
			result := got.Status.SpecResults.Entry("b")
			if tc.skip {
				requirePhase(t, got, ebsv1.BuildInfoCompleted)
				if result.Status != ebsv1.SpecSkipped || result.Message != "UpstreamBuildFailed: a" || result.DispatchCount != 0 || len(listJobs(t, client)) != 0 {
					t.Fatalf("unexpected downstream result %+v", result)
				}
			} else if !jobSpecNames(t, client)["b"] {
				t.Fatalf("expected downstream job, got %+v", result)
			}
		})
	}
}

func TestMultipleTriggersWithoutProviderEdges(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{
		"a": {}, "b": {TriggerSeeds: []string{"a", "c"}}, "c": {},
	})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecBuildFailed}, "b": {}, "c": {Status: ebsv1.SpecRunning, DispatchCount: 1},
	})
	seeded := seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"), "c": dependEntry("c"),
	}, testSources())
	client.SeedBuild(testBuildObj("specified", "repo1/a.spec", "repo1/c.spec"))
	reconcileOnce(t, c)
	if getBuildInfo(t, client).Status.SpecResults.Entry("b").Status != ebsv1.SpecPrepared {
		t.Fatal("must wait for c")
	}
	job := seedJobAt(client, seeded, "c", 1, ebsv1.JobSucceeded, testStart)
	reconcileOnce(t, c)
	if jobSpecNames(t, client)["b"] {
		t.Fatal("must wait for publication")
	}
	repo := testRpmRepoObj(testRepoURL)
	repo.Status.Repository.SourceJobNames = []string{job.Name}
	client.SeedRpmRepo(repo)
	reconcileOnce(t, c)
	if !jobSpecNames(t, client)["b"] {
		t.Fatal("one published trigger should suffice")
	}
}

func TestExpansionCannotBlockItsOwnSeed(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		c, client, _, _ := newTestController(t)
		bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
		a := ebsv1.BuildGraphNode{InDep: map[string]ebsv1.VersionConstraint{"b": {}}}
		b := ebsv1.BuildGraphNode{TriggerSeeds: []string{"a"}, OutDep: []string{"a"}}
		if bootstrap {
			a.OutDep = []string{"b"}
			b.InDep = map[string]ebsv1.VersionConstraint{"a": {}}
			b.BootstrapBreak = true
		}
		client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{"a": a, "b": b})
		bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{"a": {}, "b": {}})
		seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{"a": dependEntry("a"), "b": dependEntry("b")}, testSources())
		client.SeedBuild(testBuildObj("incremental", "repo1/a.spec"))
		reconcileOnce(t, c)
		if !jobSpecNames(t, client)["b"] {
			t.Fatalf("seed waits on downstream, need dispatch (bootstrap=%t)", bootstrap)
		}
	}
}

func TestAllTriggersWithoutOutputSkipDependents(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	client.SeedBuildGraph(bi, map[string]ebsv1.BuildGraphNode{
		"a": {}, "b": {TriggerSeeds: []string{"a", "c"}}, "c": {}, "d": {TriggerSeeds: []string{"a", "c"}},
	})
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{
		"a": {Status: ebsv1.SpecRpmDependsMissing}, "b": {}, "c": {Status: ebsv1.SpecBuildFailed}, "d": {},
	})
	seedProcessingRound(client, c, bi, map[string]specparse.SpecDepend{
		"a": dependEntry("a"), "b": dependEntry("b"), "c": dependEntry("c"), "d": dependEntry("d"),
	}, testSources())
	client.SeedBuild(testBuildObj("incremental", "repo1/a.spec", "repo1/c.spec"))
	reconcileOnce(t, c)
	got := getBuildInfo(t, client)
	requirePhase(t, got, ebsv1.BuildInfoCompleted)
	for _, name := range []string{"b", "d"} {
		result := got.Status.SpecResults.Entry(name)
		if result.Status != ebsv1.SpecSkipped || result.Message != "UpstreamBuildFailed: a, c" || len(listJobs(t, client)) != 0 {
			t.Fatalf("expected skipped dependent %s, got %+v", name, result)
		}
	}
}
