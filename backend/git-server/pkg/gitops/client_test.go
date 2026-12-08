package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git-server/pkg/auth"
)

func TestClassify(t *testing.T) {
	for _, message := range []string{
		"fatal: unable to access 'https://atomgit.com/src-openeuler/ccb.git/': Failed to connect to atomgit.com port 443 after 132123 ms: Couldn't connect to server",
		"Authentication failed",
		"SSL certificate problem: unable to get local issuer certificate",
		"fatal: write error: No space left on device",
		"fatal: unexpected error",
		"远端执行失败",
	} {
		t.Run(message, func(t *testing.T) {
			err := classify(errors.New("exit status 128"), message)
			var got *OperationError
			if !errors.As(err, &got) || got.Code != "GitOperationFailed" || !got.Retryable || got.Message != message {
				t.Fatalf("execution failure must be retryable with diagnostic preserved: %+v", got)
			}
		})
	}
	if err := classify(nil, "warning: connection reset in previous attempt"); err != nil {
		t.Fatalf("successful command classified as failure: %v", err)
	}
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		got := AsOperationError(classify(cause, ""))
		if got.Code != "OperationTimeout" || !got.Retryable {
			t.Fatalf("context classification = %+v", got)
		}
	}
}

func TestCloneAndFetchFailureClassification(t *testing.T) {
	accounts, err := auth.Load("", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"clone", "fetch"} {
		for _, tc := range []struct {
			name      string
			script    string
			code      string
			retryable bool
		}{
			{name: "missing executable", code: "GitStartFailed"},
			{name: "unknown failure", script: "echo 'unrecognized upstream failure' >&2\nexit 128\n", code: "GitOperationFailed", retryable: true},
			{name: "certificate failure", script: "echo 'SSL certificate problem: unknown CA' >&2\nexit 128\n", code: "GitOperationFailed", retryable: true},
			{name: "timeout", script: "exec /bin/sleep 30\n", code: "OperationTimeout", retryable: true},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				bin := t.TempDir()
				t.Setenv("PATH", bin)
				if tc.script != "" {
					if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+tc.script), 0700); err != nil {
						t.Fatal(err)
					}
				}
				client := New(accounts, 200*time.Millisecond)
				remote := Remote{URL: "https://example.com/repo.git", Scheme: "https", Host: "example.com", RepositoryPath: "repo.git"}
				var err error
				if operation == "clone" {
					err = client.Clone(context.Background(), remote, t.TempDir(), "test")
				} else {
					err = client.Fetch(context.Background(), remote, t.TempDir(), "test")
				}
				var got *OperationError
				if !errors.As(err, &got) || got.Code != tc.code || got.Retryable != tc.retryable {
					t.Fatalf("classification = %+v, want %s retryable=%v", got, tc.code, tc.retryable)
				}
			})
		}
	}
}
