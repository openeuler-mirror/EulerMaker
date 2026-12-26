package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

type Store struct {
	root           string
	mu             sync.RWMutex
	jobs           map[string]*jobLock
	recovered      map[string]struct{}
	uploadRecovery map[string]map[string]struct{}
	logRecovery    map[string]struct{}
	subscribers    map[string]map[chan LogEvent]struct{}
	sealer         *Sealer
	sealing        map[string]bool
}

type jobLock struct {
	sync.Mutex
	refs int
}

// retainJob counts holders and waiters so an in-use lock cannot be replaced.
// Never wait for a Job lock while holding mu; mu only protects in-memory bookkeeping.
func (s *Store) retainJob(project, job string) (*jobLock, func()) {
	key := logKey(project, job, "")
	s.mu.Lock()
	lock := s.jobs[key]
	if lock == nil {
		lock = &jobLock{}
		s.jobs[key] = lock
	}
	lock.refs++
	s.mu.Unlock()
	return lock, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.jobs, key)
		}
	}
}

func (s *Store) lockJob(project, job string) func() {
	lock, release := s.retainJob(project, job)
	lock.Lock()
	return func() { lock.Unlock(); release() }
}

type LogEvent struct {
	Sequence int64
	Data     []byte
	Complete *Artifact
}

func NewStore(root string) (*Store, error) {
	s := &Store{
		root:           root,
		jobs:           make(map[string]*jobLock),
		recovered:      make(map[string]struct{}),
		uploadRecovery: make(map[string]map[string]struct{}),
		logRecovery:    make(map[string]struct{}),
		subscribers:    make(map[string]map[chan LogEvent]struct{}),
		sealing:        make(map[string]bool),
	}
	if err := os.MkdirAll(filepath.Join(root, "artifacts"), 0750); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) CleanupTemporary(ctx context.Context, ttl time.Duration) error {
	root := filepath.Join(s.root, "artifacts")
	cutoff := time.Now().Add(-ttl)
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if entry.IsDir() {
			if (len(parts) == 2 && parts[1] != "jobs") ||
				(len(parts) == 4 && parts[3] != ".uploads") || len(parts) > 4 {
				return filepath.SkipDir
			}
			return nil
		}
		if len(parts) != 5 || !entry.Type().IsRegular() || filepath.Ext(path) != ".tmp" {
			return nil
		}
		unlock := s.lockJob(parts[0], parts[2])
		defer unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			// An upload streams outside the Job lock; its Pending record protects the body.
			artifact, err := s.readArtifact(parts[0], parts[2], strings.TrimSuffix(parts[4], ".tmp"))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if artifact != nil && artifact.State == Pending {
				return nil
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	})
}

var ErrJobRecovery = errors.New("Job recovery failed")

// recoverJob returns the first-access receipts by ID, or nil if already recovered.
// The receipts are valid only while holding the Job lock.
func (s *Store) recoverJob(project, job string) (_ map[string]*Artifact, err error) {
	if err := validateScope(project, job); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrJobRecovery, err)
		}
	}()
	key := logKey(project, job, "")
	s.mu.RLock()
	_, recovered := s.recovered[key]
	uncertain := s.uploadRecovery[key]
	s.mu.RUnlock()
	if recovered {
		// Only revisit uncertain writes. Other Pending artifacts may still be
		// streaming outside the Job lock. The Job lock protects this ID set.
		for id := range uncertain {
			a, err := s.readArtifact(project, job, id)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("recover upload metadata: %w", err)
			}
			if err := s.recoverArtifact(project, job, a); err != nil {
				return nil, fmt.Errorf("recover upload: %w", err)
			}
		}
		if len(uncertain) != 0 {
			s.mu.Lock()
			delete(s.uploadRecovery, key)
			s.mu.Unlock()
		}
		return nil, nil
	}
	artifacts, err := s.readJobArtifacts(project, job)
	if err != nil {
		return nil, fmt.Errorf("recover Job artifacts: %w", err)
	}
	for _, a := range artifacts {
		if err := s.recoverArtifact(project, job, a); err != nil {
			return nil, fmt.Errorf("recover Job artifact: %w", err)
		}
	}
	log, err := s.readLog(project, job)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("recover Job log metadata: %w", err)
	}
	if log != nil && log.State != LogCompleted {
		if err := s.recoverLog(log, artifacts); err != nil {
			return nil, fmt.Errorf("recover Job log: %w", err)
		}
	}
	// Do not retain markers for arbitrary missing Jobs requested by readers.
	if len(artifacts) != 0 || log != nil {
		s.markJobRecovered(project, job)
	}
	return artifacts, nil
}

func (s *Store) markJobRecovered(project, job string) {
	s.mu.Lock()
	s.recovered[logKey(project, job, "")] = struct{}{}
	s.mu.Unlock()
}

func (s *Store) recoverArtifact(project, job string, a *Artifact) error {
	if a.IdempotencyKey == "" || a.State != Pending {
		return nil
	}
	tmp := s.TemporaryUploadPath(project, job, a.ID)
	final := s.ArtifactPath(a)
	err := fileutil.VerifyFile(final, a.Size, a.SHA256)
	if fileutil.IsVerificationIOError(err) {
		return err
	}
	if err == nil {
		if err := s.completeArtifact(project, job, a); err != nil {
			return err
		}
		_ = os.Remove(tmp)
		return nil
	}
	if errors.Is(err, fileutil.ErrContentMismatch) {
		quarantine := filepath.Join(s.root, "artifacts", project, "jobs", job, ".quarantine")
		if err := os.MkdirAll(quarantine, 0750); err != nil {
			return err
		}
		if err := os.Rename(final, filepath.Join(quarantine, a.ID+".corrupted")); err != nil {
			return err
		}
	}
	_ = os.Remove(tmp)
	if err := s.failArtifact(project, job, a, "Corrupted", "committed content is missing or invalid"); err != nil {
		return err
	}
	return nil
}

func (s *Store) completeArtifact(project, job string, a *Artifact) error {
	now := time.Now().UTC()
	a.State, a.UpdatedAt, a.CompletedAt, a.Failure = Completed, now, &now, nil
	return s.persistArtifact(project, job, a)
}

func (s *Store) failArtifact(project, job string, a *Artifact, code, message string) error {
	now := time.Now().UTC()
	f := &FailureInfo{Code: code, Message: message, Retryable: code != "Corrupted", Time: now}
	a.State, a.UpdatedAt, a.Failure = Failed, now, f
	return s.persistArtifact(project, job, a)
}

func (s *Store) ArtifactPath(a *Artifact) string {
	return filepath.Join(s.root, filepath.FromSlash(a.StorageKey))
}

// TemporaryUploadPath locates an upload body within its Job directory.
func (s *Store) TemporaryUploadPath(project, job, id string) string {
	return filepath.Join(s.root, "artifacts", project, "jobs", job, ".uploads", id+".tmp")
}

func (s *Store) artifactMeta(project, job, id string) string {
	return filepath.Join(s.root, "artifacts", project, "jobs", job, ".artifacts", id+".json")
}

func (s *Store) persistArtifact(project, job string, a *Artifact) error {
	err := fileutil.AtomicJSON(s.artifactMeta(project, job, a.ID), a)
	if err != nil && a.IdempotencyKey != "" {
		s.markUploadRecovery(project, job, a.ID)
	}
	return err
}

// Uncached Jobs already get a full recovery on their next access.
func (s *Store) markUploadRecovery(project, job, id string) {
	key := logKey(project, job, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, recovered := s.recovered[key]; !recovered {
		return
	}
	if s.uploadRecovery[key] == nil {
		s.uploadRecovery[key] = make(map[string]struct{})
	}
	s.uploadRecovery[key][id] = struct{}{}
}

func invalidArtifactPart(part string) bool {
	return part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\`+"\x00")
}

// readArtifact and readJobArtifacts require the Job lock.
func (s *Store) readArtifact(project, job, id string) (*Artifact, error) {
	for _, part := range []string{project, job, id} {
		if invalidArtifactPart(part) {
			return nil, errors.New("invalid artifact location")
		}
	}
	b, err := os.ReadFile(s.artifactMeta(project, job, id))
	if err != nil {
		return nil, err
	}
	var a Artifact
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	if a.ID != id {
		return nil, errors.New("artifact ID mismatch")
	}
	return &a, nil
}

func (s *Store) readJobArtifacts(project, job string) (map[string]*Artifact, error) {
	dir := filepath.Dir(s.artifactMeta(project, job, ""))
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return map[string]*Artifact{}, nil
	}
	if err != nil {
		return nil, err
	}
	artifacts := make(map[string]*Artifact, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		a, err := s.readArtifact(project, job, strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		artifacts[a.ID] = a
	}
	return artifacts, nil
}

func logKey(p, j, stream string) string {
	return p + "\x00" + j + "\x00" + stream
}

func hashText(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

func sameUploadMetadata(a *Artifact, m UploadMetadata) bool {
	return a.Category == m.Category && a.FileName == m.FileName &&
		a.RelativePath == m.RelativePath && a.ContentType == m.ContentType && a.Size == m.Size && a.SHA256 == m.SHA256
}

func (s *Store) BeginUpload(project, job, key string, m UploadMetadata, maxJobSize int64) (*Artifact, bool, error) {
	unlock := s.lockJob(project, job)
	defer unlock()
	artifacts, err := s.recoverJob(project, job)
	if err != nil {
		return nil, false, err
	}
	rel, e := fileutil.SafeRelative(m.RelativePath)
	if e != nil {
		return nil, false, e
	}
	if rel == ".artifacts" || strings.HasPrefix(rel, ".artifacts/") {
		return nil, false, errors.New("reserved metadata path")
	}
	if rel == ".manifest.json" || strings.HasPrefix(rel, ".manifest.json/") ||
		strings.HasPrefix(rel, ".manifest.json.tmp-") {
		return nil, false, errors.New("reserved manifest path")
	}
	if rel == ".seal.json" || strings.HasPrefix(rel, ".seal.json/") || strings.HasPrefix(rel, ".seal.json.tmp-") {
		return nil, false, errors.New("reserved seal path")
	}
	if rel == ".uploads" || strings.HasPrefix(rel, ".uploads/") {
		return nil, false, errors.New("reserved upload path")
	}
	if rel == ".quarantine" || strings.HasPrefix(rel, ".quarantine/") {
		return nil, false, errors.New("reserved quarantine path")
	}
	if rel == ".signed" || strings.HasPrefix(rel, ".signed/") ||
		rel == ".signing" || strings.HasPrefix(rel, ".signing/") {
		return nil, false, errors.New("reserved signing path")
	}
	if rel == "logs" {
		return nil, false, errors.New("reserved log path")
	}
	for _, path := range []string{"logs/combined.log", "logs/container.log", "logs/.combined.json", "logs/.combined.index.jsonl"} {
		if rel == path || strings.HasPrefix(rel, path+"/") || strings.HasPrefix(rel, path+".tmp-") {
			return nil, false, errors.New("reserved log path")
		}
	}
	m.RelativePath = rel
	if artifacts == nil {
		artifacts, err = s.readJobArtifacts(project, job)
		if err != nil {
			return nil, false, err
		}
	}
	var old *Artifact
	for _, a := range artifacts {
		if a.IdempotencyKey == key && key != "" {
			if old != nil {
				return nil, false, errors.New("duplicate idempotency key")
			}
			old = a
		}
	}
	manifest, err := s.readManifest(project, job)
	if err != nil && !os.IsNotExist(err) {
		return nil, false, err
	}
	seal, err := s.readSeal(project, job)
	if err != nil && !os.IsNotExist(err) {
		return nil, false, err
	}
	sealed := manifest != nil || seal != nil
	same := old != nil && sameUploadMetadata(old, m)
	if same && (!sealed || old.State == Completed) {
		err := fileutil.VerifyFile(s.ArtifactPath(old), old.Size, old.SHA256)
		if fileutil.IsVerificationIOError(err) {
			return nil, false, fmt.Errorf("%w: verify upload: %w", ErrJobRecovery, err)
		}
		if err == nil {
			if old.State != Completed {
				if err := s.completeArtifact(project, job, old); err != nil {
					return nil, false, err
				}
			}
			return old, true, nil
		}
	}
	if sealed {
		if manifest != nil {
			return nil, false, errors.New("ManifestAlreadyCompleted")
		}
		return nil, false, &SealError{"ManifestSealing", 409, false}
	}
	if err := os.MkdirAll(filepath.Dir(s.TemporaryUploadPath(project, job, "")), 0750); err != nil {
		return nil, false, err
	}
	if old != nil {
		if !same {
			return nil, false, fmt.Errorf("IdempotencyConflict")
		}
		if old.State == Pending {
			return nil, false, fmt.Errorf("UploadInProgress")
		}
		for _, other := range artifacts {
			if other.ID != old.ID && other.RelativePath == rel && (other.State == Pending || other.State == Completed) {
				return nil, false, errors.New("ArtifactPathConflict")
			}
		}
		_ = os.Remove(s.TemporaryUploadPath(project, job, old.ID))
		old.State = Pending
		old.Failure = nil
		old.CompletedAt = nil
		old.UpdatedAt = time.Now().UTC()
		if e := s.persistArtifact(project, job, old); e != nil {
			return nil, false, e
		}
		return old, false, nil
	}
	var used int64
	for _, artifact := range artifacts {
		if artifact.State == Pending || artifact.State == Completed {
			if artifact.RelativePath == rel {
				return nil, false, errors.New("ArtifactPathConflict")
			}
			used += artifact.Size
		}
	}
	if used+m.Size > maxJobSize {
		return nil, false, errors.New("JobQuotaExceeded")
	}
	now := time.Now().UTC()
	id := fileutil.NewID("art")
	a := &Artifact{
		SchemaVersion:  1,
		ID:             id,
		Category:       m.Category,
		FileName:       m.FileName,
		RelativePath:   rel,
		ContentType:    m.ContentType,
		Size:           m.Size,
		SHA256:         m.SHA256,
		StorageKey:     filepath.ToSlash(filepath.Join("artifacts", project, "jobs", job, rel)),
		IdempotencyKey: key,
		State:          Pending,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if e = s.persistArtifact(project, job, a); e != nil {
		return nil, false, e
	}
	s.markJobRecovered(project, job)
	return a, false, nil
}

func (s *Store) CompleteUpload(project, job string, a *Artifact, tmp string) error {
	unlock := s.lockJob(project, job)
	defer unlock()
	if _, err := s.recoverJob(project, job); err != nil {
		return err
	}
	manifest, err := s.readManifest(project, job)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if manifest != nil {
		return errors.New("ManifestAlreadyCompleted")
	}
	seal, err := s.readSeal(project, job)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if seal != nil {
		return &SealError{"ManifestSealing", 409, false}
	}
	final := s.ArtifactPath(a)
	if err := os.MkdirAll(filepath.Dir(final), 0750); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	if d, e := os.Open(filepath.Dir(final)); e == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return s.completeArtifact(project, job, a)
}

// After a failed commit, only a confirmed missing or mismatched body permits recording failure.
func (s *Store) DeferUploadRecovery(project, job string, a *Artifact) bool {
	unlock := s.lockJob(project, job)
	defer unlock()
	err := fileutil.VerifyFile(s.ArtifactPath(a), a.Size, a.SHA256)
	if err != nil && !fileutil.IsVerificationIOError(err) {
		return false
	}
	s.markUploadRecovery(project, job, a.ID)
	return true
}

// FailUpload ends an attempt already admitted by BeginUpload. An unrelated
// recovery failure must not prevent recording the end of this upload.
func (s *Store) FailUpload(project, job string, a *Artifact, code, msg string) error {
	unlock := s.lockJob(project, job)
	defer unlock()
	return s.failArtifact(project, job, a, code, msg)
}

// GetJobArtifact returns an artifact only when it belongs to the requested Job.
func (s *Store) GetJobArtifact(project, job, id string) (*Artifact, error) {
	unlock := s.lockJob(project, job)
	defer unlock()
	artifacts, err := s.recoverJob(project, job)
	a := artifacts[id]
	if err == nil && a == nil {
		a, err = s.readArtifact(project, job, id)
	}
	if err != nil {
		return nil, err
	}
	manifest, err := s.readVerifiedManifest(project, job)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		return a, nil
	}
	for _, f := range manifest.Files {
		if f.ArtifactID != id {
			continue
		}
		if !manifest.projectArtifact(a, f) {
			return nil, ErrInvalidManifest
		}
		break
	}
	return a, nil
}

func (s *Store) ListArtifacts(project, job string, cat Category) ([]Artifact, error) {
	unlock := s.lockJob(project, job)
	defer unlock()
	artifacts, err := s.recoverJob(project, job)
	if err == nil && artifacts == nil {
		artifacts, err = s.readJobArtifacts(project, job)
	}
	if err != nil {
		return nil, err
	}
	manifest, err := s.readVerifiedManifest(project, job)
	if err != nil {
		return nil, err
	}
	if manifest != nil {
		for _, f := range manifest.Files {
			if a := artifacts[f.ArtifactID]; a != nil && !manifest.projectArtifact(a, f) {
				return nil, ErrInvalidManifest
			}
		}
	}
	var out []Artifact
	for _, a := range artifacts {
		if a.State == Completed && (cat == "" || a.Category == cat) {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := out[i].CompletedAt, out[j].CompletedAt
		if left == right || (left != nil && right != nil && left.Equal(*right)) {
			return out[i].ID < out[j].ID
		}
		return left == nil || (right != nil && left.Before(*right))
	})
	return out, nil
}

// Only request-local copies receive the final size, digest and storage key.
func (m *JobUploadManifest) projectArtifact(a *Artifact, f ManifestFile) bool {
	if f.RelativePath != a.RelativePath || f.Category != a.Category {
		return false
	}
	a.Size, a.SHA256 = f.Size, f.SHA256
	if m.SigningFingerprint != "" && isRPM(f) {
		a.StorageKey = signedStorageKey(m.Project, m.JobName, a.ID)
	}
	return true
}

// GetSealedRPMs resolves one Job's RPMs in manifest order. Callers verify the
// selected bodies after releasing the Job lock.
func (s *Store) GetSealedRPMs(project, job, fingerprint string) ([]Artifact, error) {
	unlock := s.lockJob(project, job)
	defer unlock()
	artifacts, err := s.recoverJob(project, job)
	if err != nil {
		return nil, err
	}
	manifest, err := s.readVerifiedManifest(project, job)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		return nil, ErrManifestNotReady
	}
	if manifest.SigningFingerprint != fingerprint {
		return nil, ErrManifestSigningMismatch
	}
	var rpms []Artifact
	for _, f := range manifest.Files {
		if !isRPM(f) {
			continue
		}
		a := artifacts[f.ArtifactID]
		if artifacts == nil {
			a, err = s.readArtifact(project, job, f.ArtifactID)
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		if a == nil || a.State != Completed {
			return nil, ErrSealedArtifactMissing
		}
		if !manifest.projectArtifact(a, f) {
			return nil, errors.New("artifact metadata does not match manifest")
		}
		rpms = append(rpms, *a)
	}
	return rpms, nil
}
