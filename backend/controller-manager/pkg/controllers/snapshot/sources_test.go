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
