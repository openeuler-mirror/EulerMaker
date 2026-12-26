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
	manifest      *upload.JobUploadManifest
	manifestError error
	artifact      *upload.Artifact
	artifactError error
	path          string
}

func (r *memoryArtifactReader) GetManifest(project, jobName string) (*upload.JobUploadManifest, error) {
	if r.manifestError != nil {
		return nil, r.manifestError
	}
	if r.manifest == nil || r.manifest.Project != project || r.manifest.JobName != jobName {
		return nil, os.ErrNotExist
	}
	return r.manifest, nil
}

func TestRepositoryManifestReadErrors(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		code      string
		status    int
		retryable bool
	}{
		{name: "missing", err: os.ErrNotExist, code: "ManifestNotReady", status: 422},
		{name: "corrupted", err: upload.ErrInvalidManifest, code: "ManifestInvalid", status: 422},
		{
			name:      "storage unavailable",
			err:       &os.PathError{Op: "read", Path: ".manifest.json", Err: os.ErrPermission},
			code:      "StorageError",
			status:    503,
			retryable: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &memoryArtifactReader{manifestError: test.err}
			_, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, "")
			var typed *Error
			if !errors.As(err, &typed) || typed.Code != test.code || typed.Status != test.status || typed.Retryable != test.retryable || typed.JobName != "job" {
				t.Fatalf("manifest read error: %+v", err)
			}
		})
	}
}

func (r *memoryArtifactReader) GetJobArtifact(project, jobName, id string) (*upload.Artifact, error) {
	if r.artifactError != nil {
		return nil, r.artifactError
	}
	if r.artifact == nil || r.artifact.ID != id || r.manifest.Project != project || r.manifest.JobName != jobName {
		return nil, os.ErrNotExist
	}
	return r.artifact, nil
}

func TestRepositoryArtifactReadErrors(t *testing.T) {
	manifest := &upload.JobUploadManifest{
		Project: "project", JobName: "job", State: upload.ManifestCompleted,
		Files: []upload.ManifestFile{{ArtifactID: "artifact", RelativePath: "packages/test.rpm", Category: upload.CategoryArtifact}},
	}
	manifest.Digest = upload.ManifestDigest(manifest.Files)
	for _, test := range []struct {
		name, code string
		err        error
		retryable  bool
	}{
		{"missing", "MaterializationInputExpired", os.ErrNotExist, false},
		{"storage", "StorageError", os.ErrPermission, true},
		{"recovery", "StorageError", upload.ErrJobRecovery, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := &memoryArtifactReader{manifest: manifest, artifactError: test.err}
			_, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, "")
			var typed *Error
			if !errors.As(err, &typed) || typed.Code != test.code || typed.Retryable != test.retryable {
				t.Fatalf("artifact read error: %+v", err)
			}
		})
	}
}

func (r *memoryArtifactReader) ArtifactPath(_ *upload.Artifact) string {
	return r.path
}

func TestRepositoryArtifactsReadFromInterface(t *testing.T) {
	path := filepath.Join(t.TempDir(), "package.rpm")
	data := []byte("package contents")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := fileutil.FileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	artifact := &upload.Artifact{
		ID: "artifact", State: upload.Completed,
		Size: int64(len(data)), SHA256: digest,
	}
	manifest := &upload.JobUploadManifest{
		Project: "project", JobName: "job", State: upload.ManifestCompleted,
		Files: []upload.ManifestFile{{
			ArtifactID: artifact.ID, RelativePath: "packages/package.rpm", Category: upload.CategoryArtifact,
			Size: artifact.Size, SHA256: digest,
		}},
	}
	manifest.Digest = upload.ManifestDigest(manifest.Files)
	reader := &memoryArtifactReader{manifest: manifest, artifact: artifact, path: path}
	result, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 1 || result[0].Metadata.ID != artifact.ID || result[0].Path != path || result[0].JobName != "job" {
		t.Fatalf("unexpected artifacts: %+v", result)
	}
}

func TestRepositoryInputVerification(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "package.rpm")
	if err := os.WriteFile(path, []byte("rpm"), 0600); err != nil {
		t.Fatal(err)
	}
	file := upload.ManifestFile{
		ArtifactID:   "id",
		Category:     upload.CategoryArtifact,
		RelativePath: "packages/package.rpm",
		Size:         3,
		SHA256:       "wrong",
	}
	manifest := &upload.JobUploadManifest{
		Project: "project", JobName: "job", State: upload.ManifestCompleted, Files: []upload.ManifestFile{file},
	}
	manifest.Digest = upload.ManifestDigest(manifest.Files)
	artifact := &upload.Artifact{ID: file.ArtifactID, State: upload.Completed, Size: file.Size, SHA256: file.SHA256}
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
			reader := &memoryArtifactReader{manifest: manifest, artifact: artifact, path: tc.path}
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
		reader := &memoryArtifactReader{manifest: manifest}
		_, err := repositoryArtifacts(reader, "project", []ManifestReference{{JobName: "job"}}, test.repositoryKey)
		var typed *Error
		if !errors.As(err, &typed) || typed.Code != "ManifestSigningMismatch" || typed.JobName != "job" {
			t.Fatalf("policy %+v: %v", test, err)
		}
	}
}
