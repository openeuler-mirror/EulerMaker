package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/clients/gitserver"
	ebsv1 "ebs-api/ebs/v1"
)

const testSources = `version: 1
sources:
  - name: kernel
    url: https://example.com/kernel.git
    commitID: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    ref: refs/heads/ignored
  - name: library
    url: https://example.com/library.git
    ref: refs/tags/v1
exports:
  - source: kernel
    archive:
      path: kernel.tar.gz
      prefix: kernel
`

func TestReadSourceManifestAtFixedCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", dir}, args...)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	run("init", "-q")
	path := filepath.Join(dir, ".ebs-sources.yaml")
	const original = "version: 1\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "versions"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "versions", "SOURCE"), []byte("v7.3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("versions/SOURCE", filepath.Join(dir, "source-link")); err != nil {
		t.Fatal(err)
	}
	run("add", "--", "versions/SOURCE", "source-link")
	run("add", "--", ".ebs-sources.yaml")
	run("-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	commit := strings.TrimSpace(run("rev-parse", "HEAD"))
	if err := os.WriteFile(path, []byte("changed working tree"), 0600); err != nil {
		t.Fatal(err)
	}
	client := manifestClient(t, func(w http.ResponseWriter, req *http.Request) {
		var request struct {
			Command []string `json:"command"`
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		args := append([]string{strings.TrimPrefix(request.Command[0], "git-")}, request.Command[1:]...)
		body, err := json.Marshal(map[string]any{"stdout": run(args...), "exit_code": 0})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(body)
	})
	if err := os.WriteFile(filepath.Join(dir, "versions", "SOURCE"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	value, found, readErr := readSourceFile(context.Background(), client, "https://example.com/repo.git", commit, "versions/SOURCE", ebsv1.SourceRefMaxBytes)
	if readErr != nil || !found || value != "v7.3\n" {
		t.Fatalf("fixed source file: %q %v", value, readErr)
	}
	_, _, readErr = readSourceFile(context.Background(), client, "https://example.com/repo.git", commit, "source-link", ebsv1.SourceRefMaxBytes)
	if kind, _ := gitErrorKind(readErr); kind != gitserver.ErrorValidation {
		t.Fatalf("symlink accepted: %v", readErr)
	}
	got, present, err := readSourceManifest(context.Background(), client, "https://example.com/repo.git", commit)
	if err != nil || !present || got != original {
		t.Fatalf("did not read fixed blob: %q %t %v", got, present, err)
	}
}

func TestReadSourceManifest(t *testing.T) {
	const commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const body = "version: 1\n"
	entry := fmt.Sprintf("100644 blob %s %d\t.ebs-sources.yaml\x00", commit, len(body))
	for _, tc := range []struct {
		name      string
		tree      string
		content   string
		status    int
		truncated bool
		kind      gitserver.ErrorKind
		present   bool
	}{
		{name: "regular file", tree: entry, content: body, present: true},
		{name: "executable file", tree: strings.Replace(entry, "100644", "100755", 1), content: body, present: true},
		{name: "confirmed absent"},
		{name: "symlink", tree: strings.Replace(entry, "100644", "120000", 1), kind: gitserver.ErrorValidation},
		{name: "gitlink", tree: "160000 commit " + commit + " -\t.ebs-sources.yaml\x00", kind: gitserver.ErrorValidation},
		{name: "directory", tree: "040000 tree " + commit + " -\t.ebs-sources.yaml\x00", kind: gitserver.ErrorValidation},
		{name: "oversized", tree: "100644 blob " + commit + " 65537\t.ebs-sources.yaml\x00", kind: gitserver.ErrorValidation},
		{name: "invalid size", tree: strings.Replace(entry, " 11\t", " -1\t", 1), kind: gitserver.ErrorTemporary},
		{name: "missing terminator", tree: strings.TrimSuffix(entry, "\x00"), kind: gitserver.ErrorTemporary},
		{name: "partial body", tree: entry, content: "version", kind: gitserver.ErrorTemporary},
		{name: "truncated", tree: entry, truncated: true, kind: gitserver.ErrorValidation},
		{name: "command failed", status: http.StatusUnprocessableEntity, kind: gitserver.ErrorValidation},
		{name: "output too large", status: http.StatusRequestEntityTooLarge, kind: gitserver.ErrorValidation},
		{name: "mirror absent", status: http.StatusNotFound, kind: gitserver.ErrorTemporary},
		{name: "forbidden is not invalid input", status: http.StatusForbidden, kind: gitserver.ErrorPermanent},
		{name: "unauthorized", status: http.StatusUnauthorized, kind: gitserver.ErrorPermanent},
		{name: "server failure", status: http.StatusServiceUnavailable, kind: gitserver.ErrorTemporary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shows := 0
			client := manifestClient(t, func(w http.ResponseWriter, req *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{}`))
					return
				}
				var command struct {
					Command []string `json:"command"`
				}
				if err := json.NewDecoder(req.Body).Decode(&command); err != nil {
					t.Fatal(err)
				}
				stdout := tc.tree
				switch {
				case reflect.DeepEqual(command.Command, []string{"git-ls-tree", "-l", "-z", commit, "--", ".ebs-sources.yaml"}):
				case reflect.DeepEqual(command.Command, []string{"git-show", commit + ":.ebs-sources.yaml"}):
					shows++
					stdout = tc.content
				default:
					t.Fatalf("unexpected command %v", command.Command)
				}
				encoded, err := json.Marshal(map[string]any{"stdout": stdout, "exit_code": 0, "stdout_truncated": tc.truncated})
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write(encoded)
			})
			got, present, err := readSourceManifest(context.Background(), client, "https://example.com/repo.git", commit)
			if tc.kind != "" {
				if got, classified := gitErrorKind(err); !classified || got != tc.kind {
					t.Fatalf("kind=%s err=%v, want %s", got, err, tc.kind)
				}
			} else if err != nil || present != tc.present || got != tc.content {
				t.Fatalf("got=%q present=%t err=%v", got, present, err)
			}
			if tc.content == "" && shows != 0 {
				t.Fatal("invalid or absent tree entry was read as a blob")
			}
		})
	}
	client := manifestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("invalid commit must not reach Git Server")
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, _, err := readSourceManifest(context.Background(), client, "https://example.com/repo.git", "refs/heads/master")
	if got, classified := gitErrorKind(err); !classified || got != gitserver.ErrorValidation {
		t.Fatalf("unexpected error: %v", err)
	}
}

func manifestClient(t *testing.T, serve http.HandlerFunc) *gitserver.Client {
	t.Helper()
	server := httptest.NewServer(serve)
	t.Cleanup(server.Close)
	client, err := gitserver.New(gitserver.Config{Address: server.URL, Timeout: time.Second, CacheTTL: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestParseSourceManifest(t *testing.T) {
	for _, body := range []string{
		"", "version: 2", "version: 1\nversion: 1", "version: 1\n---\nversion: 1", "version: 1\npresent: true",
		"version: 1.0", "version: '1'", "version: 1\nsources: null",
		strings.Replace(testSources, "name: kernel", "name: 123", 1),
		"version: 1\nsources: &sources []", "version: 1\nsources: *sources", "version: 1\nexports: wrong",
		strings.Replace(testSources, "commitID:", "refFrom:", 1),
		strings.Replace(testSources, "path: kernel.tar.gz", "path: kernel.tar.gz\n      format: tar.gz", 1),
		strings.Replace(testSources, "refs/tags/v1", "v1", 1),
		strings.Replace(testSources, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "abc1234", 1),
		strings.Repeat("#", ebsv1.SourceManifestMaxBytes+1),
	} {
		if _, err := parseSourceManifest(body); err == nil {
			t.Fatalf("accepted invalid manifest: %.80q", body)
		}
	}
	m, err := parseSourceManifest(testSources)
	if err != nil || !m.Present || len(m.Sources) != 2 {
		t.Fatalf("manifest=%+v err=%v", m, err)
	}
	empty, err := parseSourceManifest("version: 1\n")
	if err != nil || !empty.Present || len(empty.Sources) != 0 {
		t.Fatal("empty declaration must differ from absent file")
	}
}

func TestSourceManifestAbsentStillProducesReadyPlan(t *testing.T) {
	snapshot, build := baseObjects(branchRepos(1))
	api := &fakeClient{snapshot: snapshot, build: build}
	git := &fakeGitClient{}
	c := newTestController(t, api, git, Config{})
	if _, err := reconcileUntilWaiting(t, c); err != nil {
		t.Fatal(err)
	}
	status := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
	if !status.SourcesReady() || status.SourceManifest == nil || status.SourceManifest.Present || status.Error != nil || git.resolves != 1 {
		t.Fatalf("missing manifest was not confirmed: %+v", status)
	}
}

func TestSourcesInheritMainBranch(t *testing.T) {
	const branch = "refs/heads/openEuler-24.03-LTS-SP3"
	for _, tc := range []struct {
		name, mainRef, defaultRef, ref, commit, want string
		missing                                      bool
	}{
		{name: "main branch", mainRef: branch, want: branch},
		{name: "snapshot default", defaultRef: branch, want: branch},
		{name: "main overrides default", mainRef: branch, defaultRef: "refs/heads/other", want: branch},
		{name: "explicit ref", mainRef: branch, ref: "refs/tags/v1", want: "refs/tags/v1"},
		{name: "commit precedence", mainRef: branch, ref: "refs/heads/other", commit: resolvedCommit, want: resolvedCommit},
		{name: "missing explicit ref never falls back", mainRef: branch, ref: "refs/heads/missing", want: "refs/heads/missing", missing: true},
		{name: "missing inherited branch", mainRef: branch, want: branch, missing: true},
		{name: "tag requires selector", mainRef: "refs/tags/v1"},
		{name: "PR requires selector", mainRef: "refs/merge-requests/1/head"},
		{name: "commit only requires selector"},
		{name: "short branch rejected", mainRef: "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, build := baseObjects(branchRepos(1))
			c := newTestController(t, &fakeClient{snapshot: snapshot, build: build}, &fakeGitClient{}, Config{})
			source := ebsv1.SourceRepository{Name: "kata_integration", URL: "https://example.com/kata_integration.git", Ref: tc.ref, CommitID: tc.commit}
			task := resolveTask{repo: effectiveRepo(ebsv1.PackageRepo{Name: "pkg", URL: "https://example.com/pkg", Ref: tc.mainRef, CommitID: resolvedCommit}, tc.defaultRef), status: ebsv1.PackageRepoStatus{
				CommitID: resolvedCommit, CloneURL: "git-server:///main", SourceManifest: &ebsv1.SourceManifest{Present: true, Version: 1, Sources: []ebsv1.SourceRepository{source}},
			}}
			task.status.Sources = make(map[string]ebsv1.SourceStatus)
			calls := 0
			git := &fakeGitClient{resolve: func(repo, selector string) (string, error) {
				calls++
				if repo != source.URL || selector != tc.want {
					t.Fatalf("unexpected selection: %s %s", repo, selector)
				}
				if tc.missing {
					return "", &gitserver.Error{Kind: gitserver.ErrorNotFound}
				}
				return resolvedCommit, nil
			}}
			result := c.resolveSources(context.Background(), git, task, time.Now())
			if len(task.status.Sources) != 0 {
				t.Fatal("worker modified the persisted source map")
			}
			if tc.want == "" || tc.missing {
				if result.state != stateSkipped || result.status.Error == nil || result.status.Error.Retryable {
					t.Fatalf("expected permanent error: %+v", result)
				}
				if tc.want == "" && calls != 0 || tc.missing && calls != 1 {
					t.Fatalf("unexpected fallback: %d calls", calls)
				}
				return
			}
			if result.state != stateProgress || !result.status.SourcesReady() || calls != 1 {
				t.Fatalf("not ready: %+v", result)
			}
			if result.status.SourceManifest.Sources[0].Ref != tc.ref {
				t.Fatal("manifest input mutated")
			}
			// Persisted source commits survive restart without following the branch again.
			task.status = result.status
			c = newTestController(t, &fakeClient{snapshot: snapshot, build: build}, git, Config{})
			result = c.resolveSources(context.Background(), git, task, time.Now())
			if result.state != stateResolved || calls != 1 {
				t.Fatal("persisted source was resolved again")
			}
		})
	}
}

func TestSourcesWithSameURLKeepIndependentCommits(t *testing.T) {
	snapshot, build := baseObjects(branchRepos(1))
	api := &fakeClient{snapshot: snapshot, build: build}
	body := strings.Replace(testSources, "https://example.com/library.git", "https://example.com/kernel.git", 1)
	git := manifestGit(t, api, body)
	git.resolve = func(_ string, selector string) (string, error) {
		if selector == strings.Repeat("a", 40) {
			return selector, nil
		}
		return resolvedCommit, nil
	}
	c := newTestController(t, api, git, Config{})
	if _, err := reconcileUntilWaiting(t, c); err != nil {
		t.Fatal(err)
	}
	status := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
	if !status.SourcesReady() || status.Sources["kernel"].CommitID != strings.Repeat("a", 40) || status.Sources["library"].CommitID != resolvedCommit {
		t.Fatalf("same URL merged different sources: %+v", status)
	}
}

func manifestGit(t *testing.T, api *fakeClient, body string) *fakeGitClient {
	t.Helper()
	return &fakeGitClient{exec: func(_ context.Context, _ string, command string) (string, error) {
		status := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
		if status.CommitID == "" {
			t.Error("manifest read before main commit persisted")
		}
		switch command {
		case "git-ls-tree -l -z " + status.CommitID + " -- " + ebsv1.SourceManifestFilename:
			return fmt.Sprintf("100644 blob %s %d\t%s\x00", resolvedCommit, len(body), ebsv1.SourceManifestFilename), nil
		case "git-show " + status.CommitID + ":" + ebsv1.SourceManifestFilename:
			return body, nil
		default:
			t.Errorf("unexpected command: %s", command)
			return "", errors.New("unexpected command")
		}
	}}
}

func TestSourceResolutionPersistsStagesAndRestarts(t *testing.T) {
	snapshot, build := baseObjects(branchRepos(1))
	api := &fakeClient{snapshot: snapshot, build: build, unknownAt: 4}
	git := manifestGit(t, api, testSources)
	calls := map[string]int{}
	libraryFails := true
	git.resolve = func(repo, selector string) (string, error) {
		calls[repo]++
		if strings.Contains(repo, "kernel") || strings.Contains(repo, "library") {
			if api.snapshot.Status.PackageRepoStatuses["pkg-0"].SourceManifest == nil {
				t.Error("source resolved before manifest persisted")
			}
		}
		if strings.Contains(repo, "kernel") {
			if selector != strings.Repeat("a", 40) {
				t.Error("commit did not take priority")
			}
			return selector, nil
		}
		if strings.Contains(repo, "library") {
			if libraryFails {
				return "", &gitserver.Error{Kind: gitserver.ErrorTemporary, Err: errors.New("unavailable")}
			}
			return strings.Repeat("c", 40), nil
		}
		return resolvedCommit, nil
	}
	c := newTestController(t, api, git, Config{})
	if _, err := reconcileUntilWaiting(t, c); !errors.Is(err, errPackagesRetryable) {
		t.Fatalf("expected partial failure: %v", err)
	}
	partial := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
	if partial.CommitID != resolvedCommit || partial.Sources["kernel"].CommitID == "" || partial.SourcesReady() || partial.Error == nil {
		t.Fatalf("lost partial results: %+v", partial)
	}
	if c.failures.count(snapshot.UID, "pkg-0") != 1 {
		t.Fatal("failure budget not tracked")
	}
	// Changing upstream content and retrying a new controller cannot reread the frozen manifest/main/kernel.
	libraryFails = false
	git.exec = func(context.Context, string, string) (string, error) {
		t.Error("frozen manifest read again")
		return "", errors.New("unexpected")
	}
	c = newTestController(t, api, git, Config{})
	if _, err := reconcileUntilWaiting(t, c); err != nil {
		t.Fatal(err)
	}
	ready := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
	if api.snapshot.Status.Phase != ebsv1.SnapshotActive || !ready.SourcesReady() || ready.Error != nil || calls["https://example.com/kernel.git"] != 1 || calls[snapshot.Spec.PackageRepos[0].URL] != 1 {
		t.Fatalf("unexpected final result: %+v calls=%v", ready, calls)
	}
	api.snapshot.Status.Phase = ebsv1.SnapshotProcessing
	if _, err := reconcileUntilWaiting(t, c); err != nil || !reflect.DeepEqual(ready, api.snapshot.Status.PackageRepoStatuses["pkg-0"]) {
		t.Fatal("fixed source changed")
	}
}

func TestSourceResolutionRejectsInvalidManifest(t *testing.T) {
	snapshot, build := baseObjects(branchRepos(1))
	api := &fakeClient{snapshot: snapshot, build: build}
	git := manifestGit(t, api, strings.Replace(testSources, "commitID:", "refFrom:", 1))
	c := newTestController(t, api, git, Config{})
	if _, err := reconcileUntilWaiting(t, c); err != nil {
		t.Fatal(err)
	}
	status := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
	if api.snapshot.Status.Phase != ebsv1.SnapshotActive || status.CommitID == "" || status.Error == nil || status.Error.Retryable || status.SourcesReady() || git.resolves != 1 {
		t.Fatalf("invalid manifest accepted: %+v", status)
	}
}

func TestSourceWriteConflictDoesNotAdvance(t *testing.T) {
	snapshot, build := baseObjects(branchRepos(1))
	api := &fakeClient{snapshot: snapshot, build: build}
	git := manifestGit(t, api, testSources)
	c := newTestController(t, api, git, Config{})
	if _, err := c.sync(context.Background(), "project-a/build-a"); err != nil {
		t.Fatal(err)
	}
	api.updateErr = &clientpkg.WriteError{Outcome: clientpkg.WriteRejected, StatusCode: 409, Err: errors.New("conflict")}
	if result, err := c.sync(context.Background(), "project-a/build-a"); err != nil || !result.Requeue {
		t.Fatalf("%+v %v", result, err)
	}
	if api.snapshot.Status.PackageRepoStatuses["pkg-0"].SourceManifest != nil || git.resolves != 1 {
		t.Fatal("conflicted manifest used")
	}
	api.updateErr = nil
	if _, err := reconcileUntilWaiting(t, c); err != nil {
		t.Fatal(err)
	}
}

func TestSourceRetryExhaustionAndNoRefFallback(t *testing.T) {
	for _, kind := range []gitserver.ErrorKind{gitserver.ErrorTemporary, gitserver.ErrorNotFound} {
		snapshot, build := baseObjects(branchRepos(1))
		api := &fakeClient{snapshot: snapshot, build: build}
		git := manifestGit(t, api, testSources)
		git.resolve = func(repo, selector string) (string, error) {
			if strings.Contains(repo, "kernel") {
				if selector != strings.Repeat("a", 40) {
					t.Error("fell back to ref")
				}
				return "", &gitserver.Error{Kind: kind, Err: errors.New("failure")}
			}
			return resolvedCommit, nil
		}
		c := newTestController(t, api, git, Config{})
		for range c.config.FailureLimit {
			_, _ = reconcileUntilWaiting(t, c)
		}
		status := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
		if status.CommitID == "" || status.SourceManifest == nil || status.Error == nil || status.Error.Retryable || status.Sources["kernel"].Error == nil || status.Sources["kernel"].Error.Retryable || status.SourcesReady() || api.snapshot.Status.Phase != ebsv1.SnapshotActive {
			t.Fatalf("failed source not terminal: %+v", status)
		}
	}
}

const refFromManifest = `version: 1
sources:
  - name: kernel
    url: https://example.com/kernel.git
    refFrom:
      source: package
      manifestSource: kernel
  - name: package
    url: https://example.com/package.git
    ref: refs/heads/next
`

func TestRefFromPersistsDependencyAndValueAcrossRestart(t *testing.T) {
	for _, mode := range []string{"legacy", "manifest"} {
		t.Run(mode, func(t *testing.T) {
			expectedValue := "v7.3"
			if mode == "manifest" {
				expectedValue = "refs/tags/v7.3"
			}
			const selectedManifest = "version: 1\nsources:\n  - name: kernel\n    url: https://example.com/kernel.git\n    ref: refs/tags/v7.3\n"

			snapshot, build := baseObjects(branchRepos(1))
			api := &fakeClient{snapshot: snapshot, build: build}
			git := manifestGit(t, api, strings.Replace(refFromManifest, "    ref: refs/heads/next\n", "", 1))
			manifestExec := git.exec
			reads, packageResolves := 0, 0
			fail := true
			git.exec = func(ctx context.Context, repo, command string) (string, error) {
				if repo != "https://example.com/package.git" {
					return manifestExec(ctx, repo, command)
				}
				status := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
				if status.Sources["package"].CommitID != resolvedCommit {
					t.Fatal("read dependency before persisting commit")
				}
				switch command {
				case "git-ls-tree -l -z " + resolvedCommit + " -- .ebs-sources.yaml":
					if mode == "manifest" {
						return fmt.Sprintf("100644 blob %s %d\t.ebs-sources.yaml\x00", resolvedCommit, len(selectedManifest)), nil
					}
					return "", nil
				case "git-show " + resolvedCommit + ":.ebs-sources.yaml":
					reads++
					return selectedManifest, nil
				case "git-ls-tree -l -z " + resolvedCommit + " -- SOURCE":
					if mode == "manifest" {
						t.Fatal("unexpected fallback")
					}
					return fmt.Sprintf("100644 blob %s 6\tSOURCE\x00", resolvedCommit), nil
				case "git-show " + resolvedCommit + ":SOURCE":
					reads++
					return "v7.3\r\n", nil
				default:
					t.Fatalf("unexpected command %s", command)
					return "", nil
				}
			}
			git.resolve = func(repo, selector string) (string, error) {
				if repo == "https://example.com/package.git" {
					if selector != effectiveRepo(snapshot.Spec.PackageRepos[0], snapshot.Spec.DefaultRef).Ref {
						t.Fatalf("dependency did not inherit main branch: %s", selector)
					}
					packageResolves++
					return resolvedCommit, nil
				}
				if repo != "https://example.com/kernel.git" {
					return resolvedCommit, nil
				}
				if api.snapshot.Status.PackageRepoStatuses["pkg-0"].Sources["kernel"].RefValue != expectedValue {
					t.Fatal("resolved before persisting refValue")
				}
				if fail {
					return "", &gitserver.Error{Kind: gitserver.ErrorTemporary, Err: errors.New("unavailable")}
				}
				if selector == "refs/heads/v7.3" {
					return "", &gitserver.Error{Kind: gitserver.ErrorNotFound}
				}
				if selector != "refs/tags/v7.3" {
					t.Fatalf("unexpected selector %s", selector)
				}
				return strings.Repeat("c", 40), nil
			}
			c := newTestController(t, api, git, Config{})
			if _, err := reconcileUntilWaiting(t, c); !errors.Is(err, errPackagesRetryable) {
				t.Fatalf("expected retryable error: %v", err)
			}
			partial := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
			if partial.Sources["kernel"].RefValue != expectedValue || partial.Sources["kernel"].CommitID != "" {
				t.Fatalf("lost checkpoint: %+v", partial)
			}
			fail = false
			git.exec = func(context.Context, string, string) (string, error) { t.Fatal("re-read frozen file"); return "", nil }
			c = newTestController(t, api, git, Config{})
			if _, err := reconcileUntilWaiting(t, c); err != nil {
				t.Fatal(err)
			}
			ready := api.snapshot.Status.PackageRepoStatuses["pkg-0"]
			if !ready.SourcesReady() || ready.Sources["kernel"].CommitID != strings.Repeat("c", 40) || reads != 1 || packageResolves != 1 {
				t.Fatalf("unexpected result: %+v reads=%d resolves=%d", ready, reads, packageResolves)
			}
		})
	}
}

func TestResolveSourceValue(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		refs        map[string]string
		want        string
		kind        gitserver.ErrorKind
	}{
		{name: "commit", value: resolvedCommit, want: resolvedCommit},
		{name: "full ref", value: "refs/heads/next", refs: map[string]string{"refs/heads/next": resolvedCommit}, want: resolvedCommit},
		{name: "tag", value: "v7.3", refs: map[string]string{"refs/tags/v7.3": resolvedCommit}, want: resolvedCommit},
		{name: "branch", value: "next", refs: map[string]string{"refs/heads/next": resolvedCommit}, want: resolvedCommit},
		{name: "ambiguous even same commit", value: "next", refs: map[string]string{"refs/heads/next": resolvedCommit, "refs/tags/next": resolvedCommit}, kind: gitserver.ErrorValidation},
		{name: "missing", value: "missing", kind: gitserver.ErrorNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git := &fakeGitClient{resolve: func(_ string, ref string) (string, error) {
				if ebsv1.ValidSourceCommit(ref) {
					return ref, nil
				}
				if commit := tc.refs[ref]; commit != "" {
					return commit, nil
				}
				return "", &gitserver.Error{Kind: gitserver.ErrorNotFound}
			}}
			got, err := resolveSourceValue(context.Background(), git, "https://example.com/kernel", tc.value)
			if tc.kind != "" {
				if kind, _ := gitErrorKind(err); kind != tc.kind {
					t.Fatalf("err=%v", err)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("got=%q err=%v", got, err)
			}
		})
	}
}

func TestRefFromLegacySourceFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body, mode            string
		absent, oversize, temporary bool
		want                        resolveState
	}{
		{name: "full commit", body: resolvedCommit + "\n", want: stateProgress},
		{name: "empty", want: stateSkipped},
		{name: "multiple lines", body: "v1\nv2\n", want: stateSkipped},
		{name: "short hash", body: "abc1234\n", want: stateSkipped},
		{name: "revision expression", body: "main~1\n", want: stateSkipped},
		{name: "missing", absent: true, want: stateSkipped},
		{name: "symlink", body: "v1\n", mode: "120000", want: stateSkipped},
		{name: "oversize", oversize: true, want: stateSkipped},
		{name: "transport", temporary: true, want: stateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := parseSourceManifest(refFromManifest)
			if err != nil {
				t.Fatal(err)
			}
			task := resolveTask{repo: ebsv1.PackageRepo{URL: "https://example.com/main"}, status: ebsv1.PackageRepoStatus{CommitID: resolvedCommit, CloneURL: "git-server:///main", SourceManifest: m, Sources: map[string]ebsv1.SourceStatus{"package": {OriginURL: "https://example.com/package.git", CommitID: resolvedCommit, CloneURL: "git-server:///package"}}}}
			shows := 0
			git := &fakeGitClient{exec: func(_ context.Context, repo, command string) (string, error) {
				if repo != "https://example.com/package.git" {
					t.Fatalf("read wrong source %s", repo)
				}
				if strings.HasSuffix(command, " -- .ebs-sources.yaml") {
					return "", nil
				}
				if tc.temporary {
					return "", &gitserver.Error{Kind: gitserver.ErrorTemporary}
				}
				if strings.HasPrefix(command, "git-show ") {
					shows++
					return tc.body, nil
				}
				if tc.absent {
					return "", nil
				}
				mode := tc.mode
				if mode == "" {
					mode = "100644"
				}
				size := len(tc.body)
				if tc.oversize {
					size = ebsv1.SourceRefMaxBytes + 1
				}
				return fmt.Sprintf("%s blob %s %d\tSOURCE\x00", mode, resolvedCommit, size), nil
			}}
			c := &Controller{}
			result := c.resolveSources(context.Background(), git, task, time.Now())
			if result.state != tc.want {
				t.Fatalf("state=%s want=%s status=%+v", result.state, tc.want, result.status)
			}
			if result.status.Sources["kernel"].OriginURL != "https://example.com/kernel.git" {
				t.Fatal("failure lost source identity")
			}
			if tc.want == stateProgress && result.status.Sources["kernel"].RefValue != resolvedCommit {
				t.Fatal("value not recorded")
			}
			if (tc.absent || tc.oversize || tc.mode != "") && shows != 0 {
				t.Fatal("unsafe blob was read")
			}
		})
	}
}

func TestRefFromDependencyChainAndUnknownWrite(t *testing.T) {
	body := `version: 1
sources:
  - name: a
    url: https://example.com/a
    refFrom: {source: b, manifestSource: kernel}
  - name: b
    url: https://example.com/b
    refFrom: {source: main, manifestSource: b-version}
  - name: b-version
    url: https://example.com/b
    commitID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
`
	snapshot, build := baseObjects(branchRepos(1))
	api := &fakeClient{snapshot: snapshot, build: build, unknownAt: 4}
	git := manifestGit(t, api, body)
	manifestExec := git.exec
	git.exec = func(ctx context.Context, repo, command string) (string, error) {
		if strings.HasSuffix(command, ebsv1.SourceManifestFilename) {
			if repo == "https://example.com/b" {
				return "", nil
			}
			return manifestExec(ctx, repo, command)
		}
		if strings.Contains(command, "git-ls-tree") {
			return fmt.Sprintf("100644 blob %s 41\tSOURCE\x00", resolvedCommit), nil
		}
		if repo == "https://example.com/b" && api.snapshot.Status.PackageRepoStatuses["pkg-0"].Sources["b"].CommitID == "" {
			t.Fatal("dependent read before b persisted")
		}
		return resolvedCommit + "\n", nil
	}
	git.resolve = func(repo, selector string) (string, error) {
		if repo == "https://example.com/a" || repo == "https://example.com/b" {
			key := strings.TrimPrefix(repo, "https://example.com/")
			if api.snapshot.Status.PackageRepoStatuses["pkg-0"].Sources[key].RefValue != resolvedCommit {
				t.Fatal("value not persisted before use")
			}
		}
		return resolvedCommit, nil
	}
	c := newTestController(t, api, git, Config{})
	if _, err := reconcileUntilWaiting(t, c); err != nil {
		t.Fatal(err)
	}
	if !api.snapshot.Status.PackageRepoStatuses["pkg-0"].SourcesReady() {
		t.Fatal("chain did not complete")
	}
}

func TestRefFromAnnotatedTagWithGitServer(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	commit := run("rev-parse", "HEAD")
	run("-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "tag.gpgsign=false", "tag", "-a", "v7.3", "-m", "release")
	client := manifestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Command []string `json:"command"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		args := append([]string{"-C", dir, strings.TrimPrefix(request.Command[0], "git-")}, request.Command[1:]...)
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"stdout": string(out), "exit_code": 0})
	})
	got, err := resolveSourceValue(context.Background(), client, "https://example.com/kernel", "v7.3")
	if err != nil || got != commit {
		t.Fatalf("tag did not peel to commit: %q %v", got, err)
	}
	run("branch", "v7.3")
	_, err = resolveSourceValue(context.Background(), client, "https://example.com/kernel", "v7.3")
	if kind, _ := gitErrorKind(err); kind != gitserver.ErrorValidation {
		t.Fatalf("ambiguous name accepted: %v", err)
	}
}

func TestManifestSourceSelection(t *testing.T) {
	const prefix = "version: 1\nsources:\n  - name: kernel\n    url: https://example.com/kernel.git\n"
	for _, tc := range []struct {
		name, manifest, legacy, mode, want string
		absent                             bool
		readErr                            error
		kind                               gitserver.ErrorKind
	}{
		{name: "tag", manifest: prefix + "    ref: refs/tags/v7.3\n", want: "refs/tags/v7.3"},
		{name: "branch", manifest: prefix + "    ref: refs/heads/release\n", want: "refs/heads/release"},
		{name: "commit takes precedence", manifest: prefix + "    ref: refs/heads/next\n    commitID: " + resolvedCommit + "\n", want: resolvedCommit},
		{name: "normalized URL", manifest: strings.Replace(prefix, "https://example.com/kernel.git", "https://EXAMPLE.com:443/kernel", 1) + "    ref: refs/tags/v1\n", want: "refs/tags/v1"},
		{name: "legacy tag", absent: true, legacy: "v7.3\r\n", want: "v7.3"},
		{name: "legacy commit", absent: true, legacy: resolvedCommit + "\n", want: resolvedCommit},
		{name: "oversized selected ref", manifest: prefix + "    ref: refs/tags/" + strings.Repeat("x", ebsv1.SourceRefMaxBytes) + "\n", kind: gitserver.ErrorValidation},
		{name: "missing both", absent: true, kind: gitserver.ErrorValidation},
		{name: "legacy short SHA", absent: true, legacy: "abc1234\n", kind: gitserver.ErrorValidation},
		{name: "empty manifest", manifest: "", kind: gitserver.ErrorValidation},
		{name: "selected source must be explicit", manifest: prefix, kind: gitserver.ErrorValidation},
		{name: "missing selected source", manifest: "version: 1\n", kind: gitserver.ErrorValidation},
		{name: "invalid YAML", manifest: "[", kind: gitserver.ErrorValidation},
		{name: "unknown version", manifest: strings.Replace(prefix, "version: 1", "version: 2", 1) + "    ref: refs/heads/next\n", kind: gitserver.ErrorValidation},
		{name: "different repo", manifest: strings.Replace(prefix, "kernel.git", "other.git", 1) + "    ref: refs/heads/next\n", kind: gitserver.ErrorValidation},
		{name: "different host", manifest: strings.Replace(prefix, "example.com", "other.example", 1) + "    ref: refs/heads/next\n", kind: gitserver.ErrorValidation},
		{name: "nested refFrom", manifest: prefix + "    refFrom: {source: main, manifestSource: other}\n", kind: gitserver.ErrorValidation},
		{name: "invalid ref despite commit", manifest: prefix + "    ref: main\n    commitID: " + resolvedCommit + "\n", kind: gitserver.ErrorValidation},
		{name: "duplicate name", manifest: prefix + "    ref: refs/heads/next\n  - name: kernel\n    url: https://example.com/kernel.git\n    ref: refs/tags/v1\n", kind: gitserver.ErrorValidation},
		{name: "symlink", manifest: prefix, mode: "120000", kind: gitserver.ErrorValidation},
		{name: "directory", manifest: prefix, mode: "040000", kind: gitserver.ErrorValidation},
		{name: "oversized", manifest: strings.Repeat("#", ebsv1.SourceManifestMaxBytes+1), kind: gitserver.ErrorValidation},
		{name: "temporary read failure", readErr: &gitserver.Error{Kind: gitserver.ErrorTemporary}, kind: gitserver.ErrorTemporary},
		{name: "permission failure", readErr: &gitserver.Error{Kind: gitserver.ErrorPermanent}, kind: gitserver.ErrorPermanent},
		{name: "truncated read", readErr: gitserver.ErrCommandOutput, kind: gitserver.ErrorValidation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacyReads := 0
			git := &fakeGitClient{exec: func(_ context.Context, repo, command string) (string, error) {
				if repo != "https://example.com/package" {
					t.Fatalf("wrong repository %s", repo)
				}
				if tc.readErr != nil {
					return "", tc.readErr
				}
				switch command {
				case "git-ls-tree -l -z " + resolvedCommit + " -- .ebs-sources.yaml":
					if tc.absent {
						return "", nil
					}
					mode := tc.mode
					if mode == "" {
						mode = "100644"
					}
					return fmt.Sprintf("%s blob %s %d\t.ebs-sources.yaml\x00", mode, resolvedCommit, len(tc.manifest)), nil
				case "git-show " + resolvedCommit + ":.ebs-sources.yaml":
					return tc.manifest, nil
				case "git-ls-tree -l -z " + resolvedCommit + " -- SOURCE":
					legacyReads++
					if !tc.absent {
						t.Fatal("fallback on present or failed manifest")
					}
					if tc.legacy == "" {
						return "", nil
					}
					return fmt.Sprintf("100644 blob %s %d\tSOURCE\x00", resolvedCommit, len(tc.legacy)), nil
				case "git-show " + resolvedCommit + ":SOURCE":
					return tc.legacy, nil
				default:
					t.Fatalf("unexpected command %s", command)
					return "", nil
				}
			}}
			source := ebsv1.SourceRepository{URL: "https://example.com/kernel.git", RefFrom: &ebsv1.SourceRefFrom{Source: "package", ManifestSource: "kernel"}}
			value, err := readManifestSource(context.Background(), git, "https://example.com/package", resolvedCommit, source)
			if tc.kind != "" {
				if kind, _ := gitErrorKind(err); kind != tc.kind {
					t.Fatalf("value=%q err=%v want=%s", value, err, tc.kind)
				}
			} else if err != nil || value != tc.want {
				t.Fatalf("value=%q err=%v", value, err)
			}
			if !tc.absent && legacyReads != 0 {
				t.Fatal("unexpected legacy read")
			}
		})
	}
}

func TestManifestSourceRejectsPathMode(t *testing.T) {
	for _, body := range []string{
		strings.Replace(refFromManifest, "manifestSource: kernel", "path: SOURCE", 1),
		strings.Replace(refFromManifest, "manifestSource: kernel", "manifestSource: kernel\n      path: SOURCE", 1),
	} {
		if _, err := parseSourceManifest(body); err == nil {
			t.Fatal("path mode accepted")
		}
	}
}
