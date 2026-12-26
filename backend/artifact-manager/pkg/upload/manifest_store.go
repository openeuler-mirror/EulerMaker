package upload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"artifact-manager/pkg/fileutil"
)

var (
	ErrInvalidManifest         = errors.New("invalid manifest metadata")
	ErrManifestNotReady        = errors.New("manifest not ready")
	ErrManifestSigningMismatch = errors.New("manifest signing fingerprint mismatch")
	ErrSealedArtifactMissing   = errors.New("sealed artifact missing or incomplete")
)

func ManifestDigest(files []ManifestFile) string {
	files = append([]ManifestFile(nil), files...)
	sort.Slice(files, func(i, j int) bool { return files[i].RelativePath < files[j].RelativePath })
	var b strings.Builder
	b.WriteString("artifact-manifest-v1\n")
	for _, f := range files {
		fmt.Fprintf(&b, "%s\x00%s\x00%s\x00%d\x00%s\x00%t\n", f.RelativePath, f.ArtifactID, f.Category, f.Size, f.SHA256, f.Required)
	}
	return "sha256:" + hashText(b.String())
}

type sealRecord struct {
	Project            string                  `json:"project"`
	JobName            string                  `json:"jobName"`
	RunnerName         string                  `json:"runnerName"`
	Files              []ManifestFile          `json:"files"`
	UploadDigest       string                  `json:"uploadDigest"`
	SigningFingerprint string                  `json:"signingFingerprint,omitempty"`
	Done               map[string]ManifestFile `json:"done,omitempty"`
	CreatedAt          time.Time               `json:"createdAt"`
}

func (s *Store) sealPath(project, job string) string {
	return filepath.Join(s.root, "artifacts", project, "jobs", job, ".seal.json")
}

func (s *Store) readSeal(project, job string) (*sealRecord, error) {
	if err := validateScope(project, job); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.sealPath(project, job))
	if err != nil {
		return nil, err
	}
	var record sealRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("%w: seal record", ErrInvalidManifest)
	}
	if record.Project != project || record.JobName != job || record.UploadDigest != ManifestDigest(record.Files) {
		return nil, ErrInvalidManifest
	}
	if record.Done == nil {
		record.Done = make(map[string]ManifestFile)
	}
	return &record, nil
}

// CompleteManifest freezes original uploads and publishes only the fully prepared file set.
func (s *Store) CompleteManifest(ctx context.Context, project, job, runner string, r CompleteManifestRequest) (*JobUploadManifest, error) {
	if err := validateScope(project, job); err != nil {
		return nil, err
	}
	r.Files = append([]ManifestFile(nil), r.Files...)
	sort.Slice(r.Files, func(i, j int) bool { return r.Files[i].RelativePath < r.Files[j].RelativePath })
	digest := ManifestDigest(r.Files)
	guard, release := s.retainJob(project, job)
	defer release()
	guard.Lock()
	uploads, err := s.recoverJob(project, job)
	if err != nil {
		guard.Unlock()
		return nil, err
	}
	old, err := s.readManifest(project, job)
	if err != nil && !os.IsNotExist(err) {
		guard.Unlock()
		return nil, err
	}
	if old != nil {
		guard.Unlock()
		if old.State == ManifestCompleted && old.UploadDigest == digest {
			return old, nil
		}
		return nil, &SealError{"ManifestConflict", 409, false}
	}
	record, err := s.readSeal(project, job)
	if err != nil && !os.IsNotExist(err) {
		guard.Unlock()
		return nil, err
	}
	if record != nil && record.UploadDigest != digest {
		guard.Unlock()
		return nil, &SealError{"ManifestConflict", 409, false}
	}
	key := logKey(project, job, "")
	s.mu.RLock()
	sealing := s.sealing[key]
	s.mu.RUnlock()
	if sealing {
		guard.Unlock()
		return nil, &SealError{"ManifestInProgress", 409, true}
	}
	if len(r.Files) == 0 {
		guard.Unlock()
		return nil, errors.New("invalid manifest")
	}
	if uploads == nil {
		uploads, err = s.readJobArtifacts(project, job)
		if err != nil {
			guard.Unlock()
			return nil, err
		}
	}
	artifacts, err := validateSealInput(uploads, r.Files)
	if err != nil {
		guard.Unlock()
		return nil, err
	}
	fingerprint := s.sealer.fingerprint()
	if record == nil {
		record = &sealRecord{
			Project:            project,
			JobName:            job,
			RunnerName:         runner,
			Files:              r.Files,
			UploadDigest:       digest,
			SigningFingerprint: fingerprint,
			CreatedAt:          time.Now().UTC(),
			Done:               make(map[string]ManifestFile),
		}
		if err := fileutil.AtomicJSON(s.sealPath(project, job), record); err != nil {
			guard.Unlock()
			return nil, &SealError{"StorageError", 503, true}
		}
	}
	if record.SigningFingerprint != fingerprint {
		guard.Unlock()
		return nil, &SealError{"SigningConfigurationChanged", 503, true}
	}
	s.mu.Lock()
	s.sealing[key] = true
	s.mu.Unlock()
	guard.Unlock()
	defer func() { s.mu.Lock(); delete(s.sealing, key); s.mu.Unlock() }()

	final, err := s.prepareFiles(ctx, project, job, record, artifacts)
	if err != nil {
		return nil, err
	}
	guard.Lock()
	defer guard.Unlock()
	if ctx.Err() != nil {
		return nil, &SealError{"SigningBackendUnavailable", 503, true}
	}
	current, err := s.readSeal(project, job)
	if err != nil {
		return nil, err
	}
	if current.UploadDigest != digest || current.SigningFingerprint != fingerprint {
		return nil, &SealError{"ManifestConflict", 409, false}
	}
	now := time.Now().UTC()
	m := &JobUploadManifest{
		SchemaVersion:      1,
		Project:            project,
		JobName:            job,
		RunnerName:         record.RunnerName,
		Files:              final,
		Digest:             ManifestDigest(final),
		UploadDigest:       digest,
		SigningFingerprint: fingerprint,
		State:              ManifestCompleted,
		CreatedAt:          record.CreatedAt,
		UpdatedAt:          now,
		CompletedAt:        &now,
	}
	if err := fileutil.AtomicJSON(s.manifestPath(project, job), m); err != nil {
		return nil, &SealError{"StorageError", 503, true}
	}
	_ = os.Remove(s.sealPath(project, job))
	return m, nil
}

// Consume the request-local receipts in the order of the path-sorted manifest.
func validateSealInput(uploads map[string]*Artifact, files []ManifestFile) ([]Artifact, error) {
	for _, a := range uploads {
		if a.State == Pending {
			return nil, &SealError{"ManifestInProgress", 409, true}
		}
	}
	artifacts := make([]Artifact, 0, len(files))
	for i, f := range files {
		a, found := uploads[f.ArtifactID]
		if (i > 0 && files[i-1].RelativePath == f.RelativePath) || (found && a == nil) {
			return nil, errors.New("duplicate manifest entry")
		}
		if invalidArtifactPart(f.ArtifactID) {
			return nil, errors.New("invalid artifact location")
		}
		if !found || a.State != Completed || a.RelativePath != f.RelativePath || a.Category != f.Category || a.Size != f.Size || a.SHA256 != f.SHA256 {
			return nil, &SealError{"ArtifactMismatch", 422, false}
		}
		uploads[f.ArtifactID] = nil // Distinguish a repeated ID from a missing receipt.
		artifacts = append(artifacts, *a)
	}
	return artifacts, nil
}

func (s *Store) prepareFiles(ctx context.Context, project, job string, record *sealRecord, artifacts []Artifact) ([]ManifestFile, error) {
	final := append([]ManifestFile(nil), record.Files...)
	work := filepath.Join(s.root, "artifacts", project, "jobs", job, ".signing")
	// No previous worker for this Job remains when ownership is acquired.
	if err := os.RemoveAll(work); err != nil {
		return nil, &SealError{"StorageError", 503, true}
	}
	defer os.RemoveAll(work)
	var tasks []func(context.Context) error
	var progress sync.Mutex
	for i, f := range record.Files {
		if record.SigningFingerprint == "" || !isRPM(f) {
			continue
		}
		saved, hasSaved := record.Done[f.ArtifactID]
		tasks = append(tasks, func(ctx context.Context) error {
			if hasSaved {
				path := filepath.Join(s.root, signedStorageKey(project, job, f.ArtifactID))
				if err := verifySealFile(ctx, path, saved, "SignedPackageVerificationFailed"); err != nil {
					return err
				}
			}
			prepared, err := s.sealer.prepareRPM(ctx, s.root, project, job, artifacts[i], f)
			if err != nil {
				return err
			}
			progress.Lock()
			defer progress.Unlock()
			if hasSaved && saved != prepared {
				return &SealError{"SignedPackageVerificationFailed", 422, false}
			}
			record.Done[f.ArtifactID] = prepared
			final[i] = prepared
			if err := fileutil.AtomicJSON(s.sealPath(project, job), record); err != nil {
				return &SealError{"StorageError", 503, true}
			}
			return nil
		})
	}
	if len(tasks) > 0 {
		if err := s.sealer.run(ctx, tasks); err != nil {
			return nil, err
		}
	}
	var total int64
	for i, f := range final {
		path := s.ArtifactPath(&artifacts[i])
		if record.SigningFingerprint != "" && isRPM(f) {
			path = filepath.Join(s.root, signedStorageKey(project, job, f.ArtifactID))
		}
		if err := verifySealFile(ctx, path, f, "ArtifactMismatch"); err != nil {
			return nil, err
		}
		if f.Category == CategoryArtifact && s.sealer != nil {
			if f.Size > s.sealer.config.MaxJobSize-total {
				return nil, &SealError{"ArtifactLimitExceeded", 413, false}
			}
			total += f.Size
		}
	}
	return final, nil
}

func (s *Store) GetManifest(p, j string) (*JobUploadManifest, error) {
	unlock := s.lockJob(p, j)
	defer unlock()
	if _, err := s.recoverJob(p, j); err != nil {
		return nil, err
	}
	return s.readManifest(p, j)
}

func (s *Store) manifestPath(project, job string) string {
	return filepath.Join(s.root, "artifacts", project, "jobs", job, ".manifest.json")
}

// readVerifiedManifest requires the Job lock. An absent manifest is valid for
// public artifact reads, but cannot supply RPMs for a repository.
func (s *Store) readVerifiedManifest(project, job string) (*JobUploadManifest, error) {
	m, err := s.readManifest(project, job)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if m.State != ManifestCompleted {
		return nil, fmt.Errorf("%w: %w", ErrInvalidManifest, ErrManifestNotReady)
	}
	if m.Digest != ManifestDigest(m.Files) {
		return nil, ErrInvalidManifest
	}
	return m, nil
}

// readManifest requires the Job lock; only a missing file means the Job is unsealed.
func (s *Store) readManifest(project, job string) (*JobUploadManifest, error) {
	if err := validateScope(project, job); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.manifestPath(project, job))
	if err != nil {
		return nil, err
	}
	var manifest JobUploadManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	if manifest.Project != project || manifest.JobName != job {
		return nil, ErrInvalidManifest
	}
	return &manifest, nil
}
