package rpmrepo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// scriptedArtifactServer serves one scripted response per request and records what the client sent.
type scriptedArtifactServer struct {
	status      int
	body        string
	headers     map[string]string
	requests    []*http.Request
	requestBody []string
	server      *httptest.Server
}

func TestDeleteBuildResourcesHTTP(t *testing.T) {
	for _, resource := range []string{"repositories", "releases"} {
		for _, status := range []int{204, 202, 404, 409, 503, 200} {
			t.Run(resource+"/"+http.StatusText(status), func(t *testing.T) {
				s := newScriptedArtifactServer(t, status, "", nil)
				client := s.client(t)
				remove := client.DeleteBuildRepositories
				if resource == "releases" {
					remove = client.DeleteBuildReleases
				}
				done, err := remove(context.Background(), "project", "build")
				if done != (status == 204) || (err != nil) != (status != 204 && status != 202) {
					t.Fatalf("status=%d done=%t error=%v", status, done, err)
				}
				request := s.requests[0]
				if request.Method != http.MethodDelete || request.URL.Path != "/internal/v1/projects/project/builds/build/"+resource {
					t.Fatalf("cleanup request: %s %s", request.Method, request.URL.Path)
				}
			})
		}
	}
}

func newScriptedArtifactServer(t *testing.T, status int, body string, headers map[string]string) *scriptedArtifactServer {
	t.Helper()
	scripted := &scriptedArtifactServer{status: status, body: body, headers: headers}
	scripted.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scripted.requests = append(scripted.requests, r.Clone(context.Background()))
		raw, _ := io.ReadAll(r.Body)
		scripted.requestBody = append(scripted.requestBody, string(raw))
		for key, value := range scripted.headers {
			w.Header().Set(key, value)
		}
		if scripted.status == 0 {
			scripted.status = http.StatusOK
		}
		w.WriteHeader(scripted.status)
		_, _ = io.WriteString(w, scripted.body)
	}))
	t.Cleanup(scripted.server.Close)
	return scripted
}

func (s *scriptedArtifactServer) client(t *testing.T) ArtifactManagerClient {
	t.Helper()
	client, err := newArtifactManagerClient(s.server.URL, 5*time.Second)
	if err != nil {
		t.Fatalf("newArtifactManagerClient: %v", err)
	}
	return client
}

func repositoryResponseBody(t *testing.T, uid string) string {
	t.Helper()
	encoded, err := json.Marshal(RepositoryResponse{
		RepositoryUID: uid,
		State:         RepositoryCreating,
		Attempt:       1,
		UpdatedAt:     time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(encoded)
}

func TestArtifactClientAddressValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		address string
		timeout time.Duration
	}{
		{name: "empty", address: "", timeout: time.Second},
		{name: "scheme", address: "ftp://artifact-manager", timeout: time.Second},
		{name: "no-host", address: "http://", timeout: time.Second},
		{name: "timeout", address: "http://artifact-manager", timeout: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newArtifactManagerClient(tc.address, tc.timeout); err == nil {
				t.Fatalf("address %q with timeout %s must be rejected", tc.address, tc.timeout)
			}
		})
	}
	if _, err := newArtifactManagerClient("http://artifact-manager:8080/base", time.Second); err != nil {
		t.Fatalf("a valid address was rejected: %v", err)
	}
}

func TestArtifactClientBuildsRequestsAndParsesResponses(t *testing.T) {
	ctx := context.Background()

	t.Run("submit-repository", func(t *testing.T) {
		server := newScriptedArtifactServer(t, http.StatusAccepted, repositoryResponseBody(t, "repo-1"), nil)
		client := server.client(t)
		response, err := client.SubmitRepository(ctx, CreateRepositoryRequest{
			RepositoryUID: "repo-1", RepositoryName: testBuild, Project: testProject, BuildName: testBuild,
			TargetArch: testArch,
			Manifests:  []ManifestReference{{JobName: "job-a"}},
		})
		if err != nil {
			t.Fatalf("SubmitRepository: %v", err)
		}
		if response.RepositoryUID != "repo-1" || response.State != RepositoryCreating {
			t.Fatalf("unexpected response %+v", response)
		}
		if server.requests[0].Method != http.MethodPost || server.requests[0].URL.Path != buildPath(testProject, testBuild)+"/repositories" {
			t.Fatalf("unexpected request %s %s", server.requests[0].Method, server.requests[0].URL.Path)
		}
		if server.requests[0].Header.Get("Content-Type") != "application/json" {
			t.Fatalf("the request must carry a JSON content type")
		}
		var sent map[string]any
		if err := json.Unmarshal([]byte(server.requestBody[0]), &sent); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		want := map[string]any{
			"repositoryUID": "repo-1", "repositoryName": testBuild, "targetArch": testArch,
			"manifests": []any{map[string]any{"jobName": "job-a"}},
		}
		if !reflect.DeepEqual(sent, want) {
			t.Fatalf("unexpected request body %+v", sent)
		}
	})

	t.Run("get-repository", func(t *testing.T) {
		body := `{"repositoryUID":"repo-1","state":"Ready","attempt":1,"contentURL":"/repositories/project/builds/build/repo-1/",
			"warnings":[{"code":"PackageConflict","jobName":"job-a","message":"RPM filename conflict: x.rpm"}]}`
		server := newScriptedArtifactServer(t, http.StatusOK, body, nil)
		client := server.client(t)
		response, err := client.GetRepository(ctx, testProject, testBuild, "repo-1")
		if err != nil {
			t.Fatalf("GetRepository: %v", err)
		}
		want := []RepositoryWarning{{Code: "PackageConflict", JobName: "job-a", Message: "RPM filename conflict: x.rpm"}}
		if response.State != RepositoryReady || response.Failure != nil || !reflect.DeepEqual(response.Warnings, want) {
			t.Fatalf("unexpected response %+v", response)
		}
		if server.requests[0].Method != http.MethodGet || server.requests[0].URL.Path != buildPath(testProject, testBuild)+"/repositories/repo-1" {
			t.Fatalf("unexpected request %s %s", server.requests[0].Method, server.requests[0].URL.Path)
		}
	})

	t.Run("submit-release", func(t *testing.T) {
		body := `{"buildName":"build-a","state":"Creating","updatedAt":"2026-09-21T10:00:00Z"}`
		server := newScriptedArtifactServer(t, http.StatusAccepted, body, nil)
		client := server.client(t)
		response, err := client.SubmitRelease(ctx, CreateReleaseRequest{
			BuildName: testBuild, Project: testProject, TargetArch: testArch,
			SourceRepositoryUID: "repo-1", ExcludeSpecs: []string{"gcc"},
		})
		if err != nil {
			t.Fatalf("SubmitRelease: %v", err)
		}
		if response.State != ReleaseCreating || response.BuildName != testBuild {
			t.Fatalf("unexpected response %+v", response)
		}
		if server.requests[0].URL.Path != buildPath(testProject, testBuild)+"/releases" {
			t.Fatalf("unexpected path %q", server.requests[0].URL.Path)
		}
		var sent map[string]any
		if err := json.Unmarshal([]byte(server.requestBody[0]), &sent); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"targetArch": testArch, "sourceRepositoryUID": "repo-1", "excludeSpecs": []any{"gcc"},
		}
		if !reflect.DeepEqual(sent, want) {
			t.Fatalf("unexpected release request body: %v", sent)
		}
	})

	t.Run("get-release", func(t *testing.T) {
		body := `{"buildName":"build-a","state":"Ready","contentURL":"/repositories/project/aarch64/","updatedAt":"2026-09-21T10:00:00Z"}`
		server := newScriptedArtifactServer(t, http.StatusOK, body, nil)
		client := server.client(t)
		response, err := client.GetRelease(ctx, testProject, testBuild)
		if err != nil {
			t.Fatalf("GetRelease: %v", err)
		}
		if response.State != ReleaseReady || response.ContentURL == "" {
			t.Fatalf("ready release must return the stable entry point: %+v", response)
		}
		if server.requests[0].URL.Path != buildPath(testProject, testBuild)+"/releases" {
			t.Fatalf("unexpected get path %q", server.requests[0].URL.Path)
		}
	})
}

func TestArtifactClientValidatesRequestsLocally(t *testing.T) {
	client, err := newArtifactManagerClient("http://artifact-manager", time.Second)
	if err != nil {
		t.Fatalf("newArtifactManagerClient: %v", err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{
			name: "repository-without-manifests",
			call: func() error {
				_, err := client.SubmitRepository(ctx, CreateRepositoryRequest{RepositoryUID: "repo-1", RepositoryName: testBuild})
				return err
			},
		},
		{
			name: "repository-without-uid",
			call: func() error { _, err := client.GetRepository(ctx, testProject, testBuild, ""); return err },
		},
		{
			name: "release-without-source",
			call: func() error {
				_, err := client.SubmitRelease(ctx, CreateReleaseRequest{BuildName: testBuild})
				return err
			},
		},
		{
			name: "release-without-name",
			call: func() error { _, err := client.GetRelease(ctx, testProject, ""); return err },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil {
				t.Fatalf("invalid request must be rejected locally")
			}
			var target *artifactError
			if !errors.As(err, &target) || target.kind != artifactPermanent {
				t.Fatalf("a local contract violation must be permanent, got %v", err)
			}
		})
	}
}

func TestArtifactClientClassifiesResponses(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		status   int
		code     string
		headers  map[string]string
		wantCode string
		check    func(error) bool
		minRetry time.Duration
	}{
		{
			name:     "not-found",
			status:   http.StatusNotFound,
			code:     "RepositoryNotFound",
			wantCode: "RepositoryNotFound",
			check:    isArtifactNotFound,
		},
		{
			name:     "deleting",
			status:   http.StatusConflict,
			code:     "RepositoryDeleting",
			wantCode: "RepositoryDeleting",
			check:    isArtifactDeleting,
		},
		{
			name:     "identity-conflict",
			status:   http.StatusConflict,
			code:     "RepositoryIdentityConflict",
			wantCode: "RepositoryIdentityConflict",
			check:    func(err error) bool { return !isArtifactDeleting(err) && !isArtifactRetryable(err) },
		},
		{
			name:     "expired-input",
			status:   http.StatusGone,
			code:     "MaterializationInputExpired",
			wantCode: "MaterializationInputExpired",
			check:    func(err error) bool { return !isArtifactRetryable(err) },
		},
		{
			name:     "manifest-not-ready",
			status:   http.StatusUnprocessableEntity,
			code:     "ManifestNotReady",
			wantCode: "ManifestNotReady",
			check:    func(err error) bool { return !isArtifactRetryable(err) },
		},
		{
			name:     "unauthorized",
			status:   http.StatusUnauthorized,
			code:     "Unauthorized",
			wantCode: "Unauthorized",
			check:    func(err error) bool { return !isArtifactRetryable(err) },
		},
		{
			name:     "queue-full",
			status:   http.StatusTooManyRequests,
			code:     "RepositoryQueueFull",
			headers:  map[string]string{"Retry-After": "7"},
			wantCode: "RepositoryQueueFull",
			check:    isArtifactRetryable,
			minRetry: 7 * time.Second,
		},
		{
			name:     "storage-unavailable",
			status:   http.StatusServiceUnavailable,
			code:     "RepositoryStorageUnavailable",
			headers:  map[string]string{"Retry-After": time.Now().UTC().Add(time.Minute).Format(http.TimeFormat)},
			wantCode: "RepositoryStorageUnavailable",
			check:    isArtifactRetryable,
			minRetry: 30 * time.Second,
		},
		{
			name:     "internal-error",
			status:   http.StatusInternalServerError,
			code:     "RepositoryInternalError",
			wantCode: "RepositoryInternalError",
			check:    isArtifactRetryable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"code":"` + tc.code + `","message":"scripted"}`
			server := newScriptedArtifactServer(t, tc.status, body, tc.headers)
			client := server.client(t)
			_, err := client.GetRepository(ctx, testProject, testBuild, "repo-1")
			if err == nil {
				t.Fatalf("status %d must fail", tc.status)
			}
			if got := artifactErrorCode(err); got != tc.wantCode {
				t.Fatalf("code = %q, want %q", got, tc.wantCode)
			}
			if !tc.check(err) {
				t.Fatalf("unexpected classification for status %d: %v", tc.status, err)
			}
			if tc.minRetry > 0 {
				if got := artifactRetryAfter(err); got < tc.minRetry {
					t.Fatalf("Retry-After = %s, want at least %s", got, tc.minRetry)
				}
			}
			if len(tc.headers) == 0 && artifactRetryAfter(err) != 0 {
				t.Fatalf("a response without Retry-After must not invent a delay")
			}
		})
	}
}

func TestArtifactClientRejectsUnusableResponses(t *testing.T) {
	ctx := context.Background()

	t.Run("unparsable", func(t *testing.T) {
		server := newScriptedArtifactServer(t, http.StatusOK, "{not json", nil)
		client := server.client(t)
		_, err := client.GetRepository(ctx, testProject, testBuild, "repo-1")
		if err == nil || !isArtifactRetryable(err) {
			t.Fatalf("an unparsable body must be retryable, got %v", err)
		}
		if got := artifactErrorCode(err); got != "UnparsableResponse" {
			t.Fatalf("code = %q, want UnparsableResponse", got)
		}
	})

	t.Run("too-large", func(t *testing.T) {
		server := newScriptedArtifactServer(t, http.StatusOK, strings.Repeat("a", maxResponseBytes+1), nil)
		client := server.client(t)
		_, err := client.GetRepository(ctx, testProject, testBuild, "repo-1")
		if err == nil || !isArtifactRetryable(err) {
			t.Fatalf("an oversized body must be retryable, got %v", err)
		}
		if got := artifactErrorCode(err); got != "ResponseTooLarge" {
			t.Fatalf("code = %q, want ResponseTooLarge", got)
		}
	})

	t.Run("transport", func(t *testing.T) {
		server := newScriptedArtifactServer(t, http.StatusOK, "{}", nil)
		address := server.server.URL
		client, err := newArtifactManagerClient(address, time.Second)
		if err != nil {
			t.Fatalf("newArtifactManagerClient: %v", err)
		}
		server.server.Close()
		_, err = client.GetRepository(ctx, testProject, testBuild, "repo-1")
		if err == nil || !isArtifactRetryable(err) {
			t.Fatalf("a transport failure must be retryable, got %v", err)
		}
	})

	t.Run("context-canceled", func(t *testing.T) {
		server := newScriptedArtifactServer(t, http.StatusOK, "{}", nil)
		client := server.client(t)
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := client.GetRepository(canceled, testProject, testBuild, "repo-1")
		if err == nil || !isArtifactRetryable(err) {
			t.Fatalf("a canceled call must be retryable, got %v", err)
		}
	})
}

func TestArtifactErrorFormattingIsStable(t *testing.T) {
	cause := errors.New("boom")
	failure := &artifactError{operation: "get-repository", kind: artifactRetryable, code: "RepositoryInternalError", statusCode: 500, err: cause}
	if !errors.Is(failure, cause) {
		t.Fatalf("artifactError must unwrap to its cause")
	}
	for _, want := range []string{"get-repository", "Retryable", "RepositoryInternalError", "500", "boom"} {
		if !strings.Contains(failure.Error(), want) {
			t.Fatalf("error %q must mention %q", failure.Error(), want)
		}
	}
}

func TestRollbackBuildReleaseHTTP(t *testing.T) {
	for _, status := range []int{204, 202, 404, 409, 503, 200} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := newScriptedArtifactServer(t, status, "", nil)
			done, err := s.client(t).RollbackBuildRelease(context.Background(), "project", "build", "arch", "previous")
			if done != (status == 204) || (err != nil) != (status != 204 && status != 202) {
				t.Fatalf("status=%d done=%v error=%v", status, done, err)
			}
			if s.requests[0].Method != http.MethodPost || s.requests[0].URL.Path != "/internal/v1/projects/project/builds/build/releases/rollback" {
				t.Fatal("wrong rollback route")
			}
			var body map[string]string
			if err := json.Unmarshal([]byte(s.requestBody[0]), &body); err != nil {
				t.Fatal(err)
			}
			if body["targetArch"] != "arch" || body["previousBuild"] != "previous" {
				t.Fatalf("body=%v", body)
			}
		})
	}
}
