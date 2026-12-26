package repository

import (
	"errors"

	"artifact-manager/pkg/fileutil"
	"artifact-manager/pkg/upload"
)

// ArtifactReader provides sealed upload metadata and local artifact paths.
type ArtifactReader interface {
	GetSealedRPMs(project, jobName, fingerprint string) ([]upload.Artifact, error)
	ArtifactPath(artifact *upload.Artifact) string
}

type repositoryArtifact struct {
	Metadata upload.Artifact
	Path     string
	JobName  string
}

func repositoryArtifacts(s ArtifactReader, project string, refs []ManifestReference, fingerprint string) ([]repositoryArtifact, error) {
	var result []repositoryArtifact
	for _, ref := range refs {
		rpms, err := s.GetSealedRPMs(project, ref.JobName, fingerprint)
		switch {
		case errors.Is(err, upload.ErrManifestNotReady):
			return nil, &Error{Code: "ManifestNotReady", Status: 422, JobName: ref.JobName}
		case errors.Is(err, upload.ErrInvalidManifest):
			return nil, &Error{Code: "ManifestInvalid", Status: 422, JobName: ref.JobName}
		case errors.Is(err, upload.ErrManifestSigningMismatch):
			return nil, &Error{Code: "ManifestSigningMismatch", Status: 422, JobName: ref.JobName}
		case errors.Is(err, upload.ErrSealedArtifactMissing):
			return nil, &Error{Code: "MaterializationInputExpired", Status: 410, JobName: ref.JobName}
		case err != nil:
			return nil, &Error{Code: "StorageError", Status: 503, Retryable: true, JobName: ref.JobName}
		case len(rpms) == 0:
			return nil, &Error{Code: "ManifestContainsNoPackages", Status: 422, JobName: ref.JobName}
		}
		for _, rpm := range rpms {
			result = append(result, repositoryArtifact{Metadata: rpm, Path: s.ArtifactPath(&rpm), JobName: ref.JobName})
		}
	}
	if len(result) == 0 {
		return nil, &Error{Code: "ManifestContainsNoPackages", Status: 422}
	}
	for _, artifact := range result {
		if err := fileutil.VerifyFile(artifact.Path, artifact.Metadata.Size, artifact.Metadata.SHA256); err != nil {
			if fileutil.IsVerificationIOError(err) {
				return nil, &Error{Code: "StorageError", Status: 503, Retryable: true, JobName: artifact.JobName}
			}
			return nil, &Error{Code: "MaterializationInputExpired", Status: 410, JobName: artifact.JobName}
		}
	}
	return result, nil
}
