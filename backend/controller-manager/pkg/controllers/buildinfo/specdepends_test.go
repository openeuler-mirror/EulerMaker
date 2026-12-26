package buildinfo

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"controller-manager/pkg/clients/gitserver"
	"controller-manager/pkg/controllers/buildinfo/specparse"
	ebsv1 "ebs-api/ebs/v1"
)

func TestAssembleSpecDependsSourceReadiness(t *testing.T) {
	for _, state := range []string{"manifest unread", "associated pending", "associated failed", "ready"} {
		t.Run(state, func(t *testing.T) {
			c, client, git, _ := newTestController(t)
			snapshot := readyJobSnapshot()
			entry := snapshot.Status.PackageRepoStatuses["repo1"]
			if state == "manifest unread" {
				entry.SourceManifest = nil
			} else {
				entry.SourceManifest = &ebsv1.SourceManifest{
					Version: 1, Present: true,
					Sources: []ebsv1.SourceRepository{{Name: "code", URL: "https://example.test/code.git", Ref: "refs/heads/main"}},
				}
			}
			if state == "associated failed" {
				entry.Error = &ebsv1.PackageRepoError{Message: "source code: resolve failed"}
			}
			if state == "ready" {
				entry.Sources = map[string]ebsv1.SourceStatus{"code": {
					OriginURL: "https://example.test/code.git", CloneURL: "git-server:///git/code.git", CommitID: entry.CommitID,
				}}
				git.repo(snapshot.Spec.PackageRepos[0].URL, entry.CommitID, map[string]string{"a.spec": specText("a")})
			}
			snapshot.Status.PackageRepoStatuses["repo1"] = entry
			client.SeedSnapshot(snapshot)
			round := &reconcileRound{key: testNS + "/" + testBuild, current: testBuildInfoObj(ebsv1.BuildInfoPending), build: testBuildObj("full")}
			round.failures = c.newRoundFailures(round.key)
			read, stop, _, err := c.currentSnapshot(context.Background(), round)
			if err != nil || stop {
				t.Fatalf("snapshot: %v", err)
			}
			if len(client.snapshotReadFields) != 1 || client.snapshotReadFields[0] != "metadata,spec.defaultRef,spec.packageRepos,status.packageRepoStatuses" {
				t.Fatalf("fields=%v", client.snapshotReadFields)
			}
			asm := c.assembleSpecDepends(context.Background(), round, read)
			if asm.err != nil {
				t.Fatalf("err=%v git=%v", asm.err, git.calls)
			}
			if state == "ready" {
				if asm.incomplete || len(asm.depends) != 1 || git.callCount() != 2 {
					t.Fatalf("ready assembly=%+v git=%v", asm, git.calls)
				}
				return
			}
			if git.callCount() != 0 {
				t.Fatalf("unready sources triggered Git calls: %v", git.calls)
			}
			if state == "associated failed" {
				got := asm.failures["repo1/"]
				if got.Status != ebsv1.SpecPrepareFailed || got.Message != entry.Error.Message || asm.incomplete {
					t.Fatalf("assembly=%+v", asm)
				}
			} else if !asm.incomplete {
				t.Fatal("incomplete source inputs allowed parsing")
			}
		})
	}
}

type blockingRepoGitServer struct {
	gitserver.GitServerClient
	entered   chan struct{}
	release   chan struct{}
	specCount int
	active    atomic.Int32
	peak      atomic.Int32
}

func (g *blockingRepoGitServer) ExecCommand(ctx context.Context, originURL, command string) (string, error) {
	if strings.HasPrefix(command, "git-ls-tree ") {
		var names []string
		for i := 0; i < g.specCount; i++ {
			names = append(names, fmt.Sprintf("%02d.spec", i))
		}
		return strings.Join(names, "\n"), nil
	}
	if !strings.HasPrefix(command, "git-show ") {
		return "", fmt.Errorf("unexpected command %q", command)
	}
	active := g.active.Add(1)
	for {
		peak := g.peak.Load()
		if active <= peak || g.peak.CompareAndSwap(peak, active) {
			break
		}
	}
	g.entered <- struct{}{}
	defer g.active.Add(-1)
	select {
	case <-g.release:
		return fmt.Sprintf("Name: %s\nVersion: 1\n", strings.TrimPrefix(originURL, "https://example.test/")), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestAssembleSpecDependsBoundsParallelRepositories(t *testing.T) {
	c, _, _, _ := newTestController(t)
	git := &blockingRepoGitServer{
		entered:   make(chan struct{}, maxConcurrentRepoParses+1),
		release:   make(chan struct{}),
		specCount: 1,
	}
	c.services.(*fakeServices).git = git
	snapshot := &ebsv1.Snapshot{Status: ebsv1.SnapshotStatus{PackageRepoStatuses: map[string]ebsv1.PackageRepoStatus{}}}
	for i := 0; i <= maxConcurrentRepoParses; i++ {
		name := fmt.Sprintf("repo%02d", i)
		snapshot.Spec.PackageRepos = append(
			snapshot.Spec.PackageRepos,
			ebsv1.PackageRepo{Name: name, URL: "https://example.test/" + name},
		)
		snapshot.Status.PackageRepoStatuses[name] = ebsv1.PackageRepoStatus{
			CommitID: fmt.Sprintf("%040x", i), CloneURL: "git-server:///git/" + name,
			SourceManifest: &ebsv1.SourceManifest{Version: 1},
		}
	}
	round := &reconcileRound{key: "project/build", current: &ebsv1.BuildInfo{}, build: &ebsv1.Build{}}
	done := make(chan *specAssembly, 1)
	go func() { done <- c.assembleSpecDepends(context.Background(), round, snapshot) }()
	for i := 0; i < maxConcurrentRepoParses; i++ {
		select {
		case <-git.entered:
		case <-time.After(3 * time.Second):
			close(git.release)
			t.Fatal("repositories did not run concurrently")
		}
	}
	close(git.release)
	select {
	case result := <-done:
		if result.incomplete || len(result.depends) != maxConcurrentRepoParses+1 {
			t.Fatalf("assembly incomplete=%t, specs=%d", result.incomplete, len(result.depends))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("repository workers did not finish")
	}
	if peak := git.peak.Load(); peak != maxConcurrentRepoParses {
		t.Fatalf("peak concurrency = %d, want %d", peak, maxConcurrentRepoParses)
	}
}

func TestFetchRepoSpecsParsesFilesSequentially(t *testing.T) {
	c, _, _, _ := newTestController(t)
	git := &blockingRepoGitServer{entered: make(chan struct{}, 5), release: make(chan struct{}), specCount: 5}
	c.services.(*fakeServices).git = git
	done := make(chan bool, 1)
	go func() {
		input := repoParseInput{
			name:      "repo",
			originURL: "https://example.test/repo",
			status:    ebsv1.PackageRepoStatus{CommitID: "commit"},
		}
		_, ok := c.fetchRepoSpecs(context.Background(), git, &reconcileRound{build: testBuildObj("full")}, input, "x86_64", nil, &specAssembly{})
		done <- ok
	}()
	select {
	case <-git.entered:
	case <-time.After(3 * time.Second):
		close(git.release)
		t.Fatal("first spec download did not start")
	}
	select {
	case <-git.entered:
		close(git.release)
		t.Fatal("second spec started before the first completed")
	case <-time.After(50 * time.Millisecond):
	}
	close(git.release)
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("repo unexpectedly incomplete")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("spec parsing did not finish")
	}
	if peak := git.peak.Load(); peak != 1 {
		t.Fatalf("peak per-repo concurrency = %d, want 1", peak)
	}
}

func TestUnparsableSpecConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		clearA  bool
	}{
		{name: "missing key"},
		{name: "empty list", payload: "unparsable_spec: []\n"},
		{name: "non-list", payload: "unparsable_spec: a\n"},
		{name: "mixed list", payload: "unparsable_spec: [42, a]\n", clearA: true},
		{name: "unknown spec", payload: "unparsable_spec: [other]\n"},
		{name: "case sensitive", payload: "unparsable_spec: [A]\n"},
		{name: "repository name is not spec name", payload: "unparsable_spec: [repo1]\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, _, _ := newTestController(t)
			bi := testBuildInfoObj(ebsv1.BuildInfoPending)
			bi.Spec.BuildPayload = tt.payload
			round := &reconcileRound{key: testNS + "/" + testBuild, current: bi}
			mustParseBuildPayload(t, round)
			a := dependEntry("a")
			a.BuildRequires = map[string]ebsv1.VersionConstraint{"dependency": {}}
			b := dependEntry("b")
			b.BuildRequires = map[string]ebsv1.VersionConstraint{"dependency": {}}
			depends := map[string]specparse.SpecDepend{"a": a, "b": b}

			c.ignoreBuildRequires(round, depends)

			if cleared := len(depends["a"].BuildRequires) == 0; cleared != tt.clearA {
				t.Fatalf("a BuildRequires cleared=%t, want %t", cleared, tt.clearA)
			}
			if len(depends["b"].BuildRequires) != 1 {
				t.Fatalf("b BuildRequires = %v, want unchanged", depends["b"].BuildRequires)
			}
		})
	}
}

func TestExpandBuildSetUsesOnlyOriginalSeeds(t *testing.T) {
	full := map[string]specparse.SpecDepend{
		"a": {SpecName: "a", Provides: []string{"virtual-a"}},
		"b": {SpecName: "b", BuildRequires: map[string]ebsv1.VersionConstraint{"virtual-a": {}}},
		"c": {SpecName: "c", BuildRequires: map[string]ebsv1.VersionConstraint{"b": {}}},
	}

	got, triggers := expandBuildSet(map[string]specparse.SpecDepend{"a": full["a"]}, full, nil)
	if len(triggers) != 1 || len(triggers["b"]) != 1 || triggers["b"][0] != "a" {
		t.Fatal(triggers)
	}
	if len(got) != 2 || got["a"].SpecName != "a" || got["b"].SpecName != "b" {
		t.Fatalf("build set = %v, want only a and b", got)
	}

	got, triggers = expandBuildSet(map[string]specparse.SpecDepend{"a": full["a"], "b": full["b"]}, full, nil)
	if len(triggers) != 1 || len(triggers["c"]) != 1 || triggers["c"][0] != "b" {
		t.Fatal(triggers)
	}
	if len(got) != 3 || got["c"].SpecName != "c" {
		t.Fatalf("build set with two seeds = %v, want a, b and c", got)
	}
}

func TestExpansionCombinesBuildAndInstallTriggers(t *testing.T) {
	seeds := map[string]specparse.SpecDepend{
		"a": {Provides: []string{"virtual", "virtual"}},
		"c": {Provides: []string{"virtual"}},
		"d": {},
	}
	full := map[string]specparse.SpecDepend{
		"b": {BuildRequires: map[string]ebsv1.VersionConstraint{"virtual": {}, "a": {}}},
	}
	repo := testSources(testRpm("libd", "d", "1"), testRpm("b", "b", "1", "libd")).RepoLayer
	_, triggers := expandBuildSet(seeds, full, repo)
	if !slices.Equal(triggers["b"], []string{"a", "c", "d"}) {
		t.Fatal(triggers)
	}
}
