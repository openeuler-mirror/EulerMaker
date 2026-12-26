package repository

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"artifact-manager/pkg/fileutil"
	"artifact-manager/pkg/upload"
)

type memoryArtifactReader struct {
	rpms  []upload.Artifact
	err   error
	calls int
}

func (r *memoryArtifactReader) GetSealedRPMs(project, jobName, fingerprint string) ([]upload.Artifact, error) {
	r.calls++
	return r.rpms, r.err
}

func (r *memoryArtifactReader) ArtifactPath(a *upload.Artifact) string {
	return a.StorageKey
}

func TestRepositoryReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		code      string
		status    int
		retryable bool
	}{
		{"manifest not ready", upload.ErrManifestNotReady, "ManifestNotReady", 422, false},
		{"invalid manifest", upload.ErrInvalidManifest, "ManifestInvalid", 422, false},
		{"fingerprint", upload.ErrManifestSigningMismatch, "ManifestSigningMismatch", 422, false},
		{"missing RPM", upload.ErrSealedArtifactMissing, "MaterializationInputExpired", 410, false},
		{"storage", &os.PathError{Op: "read", Path: ".manifest.json", Err: os.ErrPermission}, "StorageError", 503, true},
		{"recovery", upload.ErrJobRecovery, "StorageError", 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &memoryArtifactReader{err: tc.err}
			_, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, "")
			var got *Error
			if !errors.As(err, &got) || got.Code != tc.code || got.Status != tc.status || got.Retryable != tc.retryable || got.JobName != "job" {
				t.Fatalf("read sealed RPMs: %#v", err)
			}
		})
	}
}

func TestRepositoryReadsOneBatchPerJob(t *testing.T) {
	root := t.TempDir()
	reader := &memoryArtifactReader{}
	for _, name := range []string{"a.rpm", "b.rpm"} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		digest, err := fileutil.FileSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
		reader.rpms = append(reader.rpms, upload.Artifact{ID: name, StorageKey: path, Size: int64(len(name)), SHA256: digest})
	}
	result, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, "")
	if err != nil || reader.calls != 1 || len(result) != len(reader.rpms) {
		t.Fatalf("reads = %d, result = %+v, error = %v", reader.calls, result, err)
	}
	for i, rpm := range reader.rpms {
		if result[i].Metadata.ID != rpm.ID || result[i].Path != rpm.StorageKey || result[i].JobName != "job" {
			t.Fatalf("unexpected artifact: %+v", result[i])
		}
	}
}

func TestRepositoryInputVerification(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "package.rpm")
	if err := os.WriteFile(path, []byte("rpm"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, code string
		status           int
		retryable        bool
	}{
		{"read failure", dir, "StorageError", 503, true},
		{"missing", path + ".missing", "MaterializationInputExpired", 410, false},
		{"mismatch", path, "MaterializationInputExpired", 410, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &memoryArtifactReader{rpms: []upload.Artifact{{StorageKey: tc.path, Size: 3, SHA256: "wrong"}}}
			_, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, "")
			var got *Error
			if !errors.As(err, &got) || got.Code != tc.code || got.Status != tc.status || got.Retryable != tc.retryable || got.JobName != "job" {
				t.Fatalf("input verification: %#v", err)
			}
		})
	}
}

func TestRepositoryArtifactsIdentifyBadManifest(t *testing.T) {
	const project, job = "project", "job"
	ref := []ManifestReference{{JobName: job}}
	tests := []struct {
		name     string
		manifest *upload.JobUploadManifest
		code     string
	}{
		{name: "missing", code: "ManifestNotReady"},
		{name: "incomplete", manifest: &upload.JobUploadManifest{State: "Pending"}, code: "ManifestNotReady"},
		{
			name:     "invalid digest",
			manifest: &upload.JobUploadManifest{State: upload.ManifestCompleted, Digest: "bad"},
			code:     "ManifestInvalid",
		},
		{
			name: "no RPM",
			manifest: &upload.JobUploadManifest{
				State: upload.ManifestCompleted,
				Files: []upload.ManifestFile{
					{
						RelativePath: "logs/build.log",
						Category:     upload.CategoryLog,
					},
				},
			},
			code: "ManifestContainsNoPackages",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.manifest != nil {
				tt.manifest.Project = project
				tt.manifest.JobName = job
				if tt.name == "no RPM" {
					tt.manifest.Digest = upload.ManifestDigest(tt.manifest.Files)
				}
				if err := fileutil.AtomicJSON(filepath.Join(root, "artifacts", project, "jobs", job, ".manifest.json"), tt.manifest); err != nil {
					t.Fatal(err)
				}
			}
			store, err := upload.NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			_, err = repositoryArtifacts(store, project, ref, "")
			var typed *Error
			if !errors.As(err, &typed) || typed.Code != tt.code || typed.JobName != job {
				t.Fatalf("error = %v, want code %q and job name %q", err, tt.code, job)
			}
		})
	}
}

func TestRepositoryManifestSigningPolicy(t *testing.T) {
	for _, test := range []struct {
		manifestKey, repositoryKey string
	}{
		{manifestKey: "", repositoryKey: "key"},
		{manifestKey: "key", repositoryKey: ""},
		{manifestKey: "other", repositoryKey: "key"},
	} {
		manifest := &upload.JobUploadManifest{
			Project:            "project",
			JobName:            "job",
			State:              upload.ManifestCompleted,
			Digest:             upload.ManifestDigest(nil),
			SigningFingerprint: test.manifestKey,
		}
		root := t.TempDir()
		if err := fileutil.AtomicJSON(filepath.Join(root, "artifacts/project/jobs/job/.manifest.json"), manifest); err != nil {
			t.Fatal(err)
		}
		reader, err := upload.NewStore(root)
		if err != nil {
			t.Fatal(err)
		}
		_, err = repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, test.repositoryKey)
		var typed *Error
		if !errors.As(err, &typed) || typed.Code != "ManifestSigningMismatch" || typed.JobName != "job" {
			t.Fatalf("policy %+v: %v", test, err)
		}
	}
}
