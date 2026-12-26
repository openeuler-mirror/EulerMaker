package repository

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"artifact-manager/pkg/diagnostics"
	"artifact-manager/pkg/fileutil"
)

type Manager struct {
	root               string
	timeout            time.Duration
	signingFingerprint string
	materializer       Materializer
	mu                 sync.RWMutex
	records            map[string]*RepositoryRecord
	completions        map[string]*RepositoryRecord
	cleaningBuilds     map[string]bool
	metadataPaths      map[string]string
	queued             map[string]bool
	running            map[string]bool
	queue              chan string
	ctx                context.Context
	cancel             context.CancelFunc
}

func NewManager(root string, c Config, materializer Materializer, signingFingerprint string) (*Manager, error) {
	if err := os.MkdirAll(filepath.Join(root, "repositories"), 0750); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		root:               root,
		timeout:            c.Timeout,
		signingFingerprint: signingFingerprint,
		materializer:       materializer,
		records:            map[string]*RepositoryRecord{},
		queued:             map[string]bool{},
		running:            map[string]bool{},
		queue:              make(chan string, c.QueueCapacity),
		ctx:                ctx,
		cancel:             cancel,
	}
	if err := m.load(); err != nil {
		cancel()
		return nil, diagnostics.Wrap("load repository records", err)
	}
	if err := m.recover(c.WorkTTL); err != nil {
		cancel()
		return nil, diagnostics.Wrap("recover repositories and clean expired work", err)
	}
	m.retryPending()
	for i := 0; i < c.Workers; i++ {
		go m.worker()
	}
	go m.recoverQueue()
	return m, nil
}

var errInvalidRepositoryContent = errors.New("invalid repository content")

func isRepositoryStorageError(err error) bool {
	return err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errInvalidRepositoryContent)
}

func readRecoveryIndex(directory string) (Index, error) {
	var index Index
	root, err := os.Lstat(directory)
	if err != nil {
		return index, err
	}
	if !root.IsDir() {
		return index, errInvalidRepositoryContent
	}
	path := filepath.Join(directory, ".repository.json")
	info, err := os.Lstat(path)
	if err != nil {
		return index, err
	}
	if !info.Mode().IsRegular() {
		return index, errInvalidRepositoryContent
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return index, err
	}
	if json.Unmarshal(data, &index) != nil {
		return index, errInvalidRepositoryContent
	}
	return index, nil
}

func (m *Manager) recover(workTTL time.Duration) error {
	now := time.Now().UTC()
	for uid, record := range m.records {
		final := m.RepositoryPath(record)
		if record.State != RepositoryCreating {
			continue
		}
		if record.SigningFingerprint != m.signingFingerprint {
			continue
		}
		index, err := readRecoveryIndex(final)
		if isRepositoryStorageError(err) {
			return diagnostics.Wrap("read repository index", err)
		}
		if err != nil || index.RepositoryUID != uid || index.RequestDigest != record.RequestDigest ||
			index.SigningFingerprint != record.SigningFingerprint {
			continue
		}
		digest, err := digestDirectory(final)
		if isRepositoryStorageError(err) {
			return diagnostics.Wrap("compute repository directory digest", err)
		}
		if err != nil || digest != index.RepositoryDigest {
			continue
		}
		record.State, record.RepositoryDigest = RepositoryReady, digest
		record.Warnings = index.Warnings
		record.ContentURL, record.UpdatedAt, record.CompletedAt = repositoryContentURL(record), now, &now
		if err := m.persist(record); err != nil {
			return err
		}
		delete(m.records, uid)
	}
	return fileutil.CleanupRepositoryWork(m.root, "history", now.Add(-workTTL))
}

func (m *Manager) load() error {
	paths, err := fileutil.RepositoryMetadataPaths(m.root, "history")
	if err != nil {
		return err
	}
	m.metadataPaths = paths
	for uid := range paths {
		state, err := m.scanRecord(uid)
		if err != nil {
			return diagnostics.Wrap("read repository metadata state", err)
		}
		if state != RepositoryCreating && state != RepositoryDeleting {
			continue
		}
		record, err := m.readRecord(uid)
		if err != nil {
			return diagnostics.Wrap("read active repository metadata", err)
		}
		if record == nil {
			continue
		}
		if record.State == RepositoryCreating || record.State == RepositoryDeleting {
			m.records[uid] = record
		}
	}
	return nil
}

func (m *Manager) scanRecord(uid string) (RepositoryState, error) {
	file, err := os.Open(m.metaPath(uid))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var header struct {
		RepositoryUID string          `json:"repositoryUID"`
		Project       string          `json:"project"`
		BuildName     string          `json:"buildName"`
		TargetArch    string          `json:"targetArch"`
		State         RepositoryState `json:"state"`
	}
	decodeErr := json.NewDecoder(file).Decode(&header)
	closeErr := file.Close()
	location := &RepositoryRecord{
		RepositoryUID: uid, Project: header.Project, BuildName: header.BuildName, TargetArch: header.TargetArch,
	}
	if decodeErr != nil {
		return "", diagnostics.Wrap("decode repository metadata", decodeErr)
	}
	if closeErr != nil {
		return "", closeErr
	}
	if header.RepositoryUID != uid || header.State == "" ||
		!validIdentifier(header.Project) || !validIdentifier(header.TargetArch) || !validIdentifier(header.BuildName) ||
		m.metaPath(uid) != m.recordMetaPath(location) {
		return "", diagnostics.NewError("repository metadata identity, state or scope is invalid")
	}
	return header.State, nil
}

func (m *Manager) readRecord(uid string) (*RepositoryRecord, error) {
	if m.metaPath(uid) == "" {
		return nil, nil
	}
	file, err := os.Open(m.metaPath(uid))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record RepositoryRecord
	decodeErr := json.NewDecoder(file).Decode(&record)
	closeErr := file.Close()
	if decodeErr != nil {
		return nil, diagnostics.Wrap("decode repository metadata", decodeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if record.RepositoryUID != uid ||
		!validIdentifier(record.Project) || !validIdentifier(record.TargetArch) || !validIdentifier(record.BuildName) ||
		m.metaPath(uid) != m.recordMetaPath(&record) {
		return nil, diagnostics.NewError("repository metadata identity or scope is invalid")
	}
	if record.State == RepositoryReady {
		if _, err := os.Stat(filepath.Join(m.RepositoryPath(&record), ".repository.json")); err != nil {
			if !os.IsNotExist(err) {
				return nil, err
			}
			now := time.Now().UTC()
			record.State = RepositoryFailed
			record.Failure = &FailureInfo{
				Code:      "RepositoryContentMissing",
				Message:   "RepositoryContentMissing",
				Retryable: false,
				Time:      now,
			}
			record.ContentURL = ""
			record.UpdatedAt = now
		}
	}
	return &record, nil
}

func (m *Manager) recordLocked(uid string) (*RepositoryRecord, error) {
	if record := m.records[uid]; record != nil {
		return record, nil
	}
	return m.readRecord(uid)
}

func normalizeRepositoryRequest(in CreateRepositoryRequest) (CreateRepositoryRequest, string, error) {
	if !validIdentifier(in.RepositoryUID) || !validIdentifier(in.RepositoryName) || !validIdentifier(in.Project) || !validIdentifier(in.BuildName) || in.RepositoryName != in.BuildName || !validIdentifier(in.TargetArch) || len(in.Manifests) == 0 || (in.BaseRepositoryUID != "" && (!validIdentifier(in.BaseRepositoryUID) || in.BaseRepositoryUID == in.RepositoryUID)) {
		return in, "", &Error{Code: "InvalidRepositoryRequest", Status: 422}
	}
	sort.Slice(in.Manifests, func(i, j int) bool { return in.Manifests[i].JobName < in.Manifests[j].JobName })
	seen := map[string]bool{}
	for _, ref := range in.Manifests {
		if !validIdentifier(ref.JobName) || seen[ref.JobName] {
			return in, "", &Error{Code: "InvalidManifestReference", Status: 422}
		}
		seen[ref.JobName] = true
	}
	uid := UID(in.Project, in.BuildName, in.BaseRepositoryUID, in.Manifests)
	if in.RepositoryUID != uid {
		return in, "", &Error{Code: "RepositoryUIDMismatch", Status: 422}
	}
	data, _ := json.Marshal(in)
	digest := sha256.Sum256(data)
	return in, hex.EncodeToString(digest[:]), nil
}

func UID(project, buildName, baseUID string, manifests []ManifestReference) string {
	h := sha256.New()
	for _, value := range []string{project, buildName, baseUID} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		h.Write(length[:])
		h.Write([]byte(value))
	}
	for _, ref := range manifests {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(ref.JobName)))
		h.Write(length[:])
		h.Write([]byte(ref.JobName))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (m *Manager) Submit(in CreateRepositoryRequest) (*RepositoryRecord, int, error) {
	in, digest, err := normalizeRepositoryRequest(in)
	if err != nil {
		return nil, 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cleaningBuilds[buildCleanupKey(in.Project, in.BuildName)] {
		return nil, 0, &Error{Code: "RepositoryDeleting", Status: 409}
	}
	if err := CheckBuildActive(m.root, in.Project, in.BuildName); err != nil {
		return nil, 0, err
	}
	old, err := m.recordLocked(in.RepositoryUID)
	if err != nil {
		return nil, 0, &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
	}
	if old != nil && old.RequestDigest == digest && old.State == RepositoryReady {
		return cloneRepository(old), 200, nil
	}
	if old != nil && old.RequestDigest == digest && (old.State == RepositoryCreating || old.State == RepositoryFailed) && old.SigningFingerprint != m.signingFingerprint {
		return nil, 0, &Error{Code: "SigningConfigurationChanged", Status: 503, Retryable: true}
	}
	if in.BaseRepositoryUID != "" {
		base, err := m.recordLocked(in.BaseRepositoryUID)
		if err != nil {
			return nil, 0, &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
		}
		if base == nil || base.State != RepositoryReady || base.Project != in.Project || base.TargetArch != in.TargetArch {
			return nil, 0, &Error{Code: "BaseRepositoryNotReady", Status: 422}
		}
		if base.SigningFingerprint != m.signingFingerprint {
			return nil, 0, &Error{Code: "BaseRepositorySigningMismatch", Status: 422}
		}
	}
	if old != nil {
		if old.RequestDigest != digest {
			return nil, 0, &Error{Code: "RepositoryIdentityConflict", Status: 409}
		}
		switch old.State {
		case RepositoryReady:
			return cloneRepository(old), 200, nil
		case RepositoryDeleting:
			return nil, 0, &Error{Code: "RepositoryDeleting", Status: 409}
		case RepositoryCreating:
			return cloneRepository(old), 202, nil
		case RepositoryFailed:
			if old.Failure == nil || !old.Failure.Retryable {
				return cloneRepository(old), 200, nil
			}
			if len(m.queue) >= cap(m.queue) {
				return nil, 0, &Error{Code: "RepositoryQueueFull", Status: 429, Retryable: true}
			}
			old.Attempt++
			old.State, old.Failure, old.UpdatedAt = RepositoryCreating, nil, time.Now().UTC()
			if err := m.persist(old); err != nil {
				return nil, 0, &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
			}
			m.records[old.RepositoryUID] = old
			m.enqueueLocked(old.RepositoryUID)
			return cloneRepository(old), 202, nil
		}
	}
	if len(m.queue) >= cap(m.queue) {
		return nil, 0, &Error{Code: "RepositoryQueueFull", Status: 429, Retryable: true}
	}
	now := time.Now().UTC()
	record := &RepositoryRecord{
		SchemaVersion:      1,
		RepositoryUID:      in.RepositoryUID,
		RepositoryName:     in.RepositoryName,
		Project:            in.Project,
		BuildName:          in.BuildName,
		TargetArch:         in.TargetArch,
		BaseRepositoryUID:  in.BaseRepositoryUID,
		Manifests:          in.Manifests,
		RequestDigest:      digest,
		SigningFingerprint: m.signingFingerprint,
		State:              RepositoryCreating,
		Attempt:            1,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := m.persist(record); err != nil {
		return nil, 0, &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
	}
	m.records[record.RepositoryUID] = record
	m.enqueueLocked(record.RepositoryUID)
	return cloneRepository(record), 202, nil
}

func (m *Manager) enqueueLocked(uid string) {
	if m.queued[uid] || m.running[uid] {
		return
	}
	select {
	case m.queue <- uid:
		m.queued[uid] = true
	default:
	}
}

func (m *Manager) worker() {
	for {
		select {
		case <-m.ctx.Done():
			return
		case uid := <-m.queue:
			m.mu.Lock()
			delete(m.queued, uid)
			record := cloneRepository(m.records[uid])
			if record == nil || m.running[uid] ||
				(record.State != RepositoryCreating && record.State != RepositoryDeleting) {
				m.mu.Unlock()
				continue
			}
			m.running[uid] = true
			var baseErr error
			if record.State == RepositoryCreating {
				if record.BaseRepositoryUID != "" {
					base, err := m.recordLocked(record.BaseRepositoryUID)
					if err != nil {
						baseErr = &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
					} else if base == nil || base.State != RepositoryReady {
						baseErr = &Error{Code: "BaseRepositoryNotReady", Status: 422}
					} else {
						record.baseBuildName = base.BuildName
					}
				}
			}
			m.mu.Unlock()
			if record.State == RepositoryDeleting {
				m.remove(uid)
				m.mu.Lock()
				delete(m.running, uid)
				m.mu.Unlock()
				continue
			}
			if baseErr != nil {
				m.finish(record, Result{}, baseErr)
				continue
			}
			ctx, cancel := context.WithTimeout(m.ctx, m.timeout)
			result, err := m.materializer.Materialize(ctx, *record)
			cancel()
			m.finish(record, result, err)
		}
	}
}

func (m *Manager) finish(completed *RepositoryRecord, result Result, materializeErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	uid := completed.RepositoryUID
	record := cloneRepository(m.records[uid])
	if record == nil || record.State != RepositoryCreating {
		delete(m.running, uid)
		// A concurrent DELETE owns cleanup; retryPending schedules it after this worker exits.
		return
	}
	delete(m.running, uid)
	now := time.Now().UTC()
	record.UpdatedAt = now
	if materializeErr != nil {
		var typed *Error
		if !errors.As(materializeErr, &typed) {
			typed = &Error{Code: "RepositoryMaterializationFailed", Retryable: true}
		}
		diagnostics.LogError(materializeErr, "repository materialize failed",
			"component", "repository", "operation", "materialize", "project", record.Project,
			"build", record.BuildName, "repository", uid, "job", typed.JobName, "code", diagnostics.Code(typed.Code))
		record.State = RepositoryFailed
		record.Failure = &FailureInfo{
			Code:      typed.Code,
			Message:   typed.Code,
			Retryable: typed.Retryable,
			JobName:   typed.JobName,
			Time:      now,
		}
	} else {
		record.State, record.RepositoryDigest = RepositoryReady, result.Digest
		record.Warnings = result.Warnings
		record.ContentURL = repositoryContentURL(record)
		record.CompletedAt = &now
	}
	// Keep Creating visible until the result is durable. Retry only the write, not materialization.
	if m.completions == nil {
		m.completions = make(map[string]*RepositoryRecord)
	}
	m.completions[uid] = record
	m.persistCompletionLocked(uid)
}

func (m *Manager) persistCompletionLocked(uid string) {
	if err := m.persist(m.completions[uid]); err != nil {
		return
	}
	delete(m.completions, uid)
	delete(m.records, uid)
}

func (m *Manager) recoverQueue() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.retryPending()
		}
	}
}

// retryPending requeues unfinished work without duplicating queued or running tasks.
func (m *Manager) retryPending() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for uid, record := range m.records {
		if m.completions[uid] != nil {
			m.persistCompletionLocked(uid)
			continue
		}
		if record.State == RepositoryCreating || record.State == RepositoryDeleting {
			m.enqueueLocked(uid)
		}
	}
}

func (m *Manager) Stop() {
	m.cancel()
}

func (m *Manager) Get(uid string) (*RepositoryRecord, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, err := m.recordLocked(uid)
	if err != nil {
		return nil, false, err
	}
	if m.records[uid] != nil {
		return cloneRepository(record), true, nil
	}
	return record, record != nil, nil
}

func (m *Manager) Delete(uid string) (*RepositoryRecord, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.recordLocked(uid)
	if err != nil {
		return nil, 0, &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
	}
	if record == nil {
		return nil, 204, nil
	}
	if m.cleaningBuilds[buildCleanupKey(record.Project, record.BuildName)] {
		return nil, 0, &Error{Code: "RepositoryDeleting", Status: 409}
	}
	record = cloneRepository(record)
	if record.State != RepositoryDeleting {
		record.State, record.UpdatedAt = RepositoryDeleting, time.Now().UTC()
		if err := m.persist(record); err != nil {
			return nil, 0, &Error{Code: "RepositoryStorageUnavailable", Status: 503, Retryable: true}
		}
		m.records[uid] = record
		delete(m.completions, uid)
	}
	m.enqueueLocked(uid)
	return cloneRepository(record), 202, nil
}

func (m *Manager) remove(uid string) {
	m.mu.RLock()
	record := cloneRepository(m.records[uid])
	m.mu.RUnlock()
	if record == nil || record.State != RepositoryDeleting {
		return
	}
	source := m.RepositoryPath(record)
	trashDir := filepath.Join(m.root, "repositories", record.Project, record.TargetArch, "history", record.BuildName, ".trash")
	if err := os.MkdirAll(trashDir, 0750); err != nil {
		diagnostics.LogError(err, "repository delete failed",
			"component", "repository", "operation", "delete", "project", record.Project, "build", record.BuildName,
			"record", record.RepositoryUID)
		return
	}
	// Reuse the same destination after a failed removal or restart.
	trash := filepath.Join(trashDir, uid+"-deleting")
	if err := os.Rename(source, trash); err != nil && !os.IsNotExist(err) {
		diagnostics.LogError(err, "repository delete failed",
			"component", "repository", "operation", "delete", "project", record.Project, "build", record.BuildName,
			"record", record.RepositoryUID)
		return
	}
	if err := os.RemoveAll(trash); err != nil {
		diagnostics.LogError(err, "repository delete failed",
			"component", "repository", "operation", "delete", "project", record.Project, "build", record.BuildName,
			"record", record.RepositoryUID)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if record := m.records[uid]; record != nil && record.State == RepositoryDeleting {
		if err := os.Remove(m.metaPath(uid)); err != nil && !os.IsNotExist(err) {
			diagnostics.LogError(err, "repository delete failed",
				"component", "repository", "operation", "delete", "project", record.Project, "build", record.BuildName,
				"record", record.RepositoryUID)
			return
		}
		delete(m.records, uid)
		delete(m.metadataPaths, uid)
	}
}

func (m *Manager) persist(record *RepositoryRecord) (err error) {
	defer func() {
		if err != nil {
			diagnostics.LogError(err, "repository persist failed",
				"component", "repository", "operation", "persist", "project", record.Project, "build", record.BuildName,
				"record", record.RepositoryUID)
		}
	}()
	// The immutable .repository.json is the RPM index. Keep only control-plane
	// state in metadata, otherwise every completed repository duplicates it.
	light := *record
	light.RPMs = nil
	path := m.recordMetaPath(record)
	if previous := m.metaPath(record.RepositoryUID); previous != "" && previous != path {
		return errors.New("repository metadata scope changed")
	}
	if err := fileutil.AtomicJSON(path, &light); err != nil {
		return err
	}
	if m.metadataPaths == nil {
		m.metadataPaths = make(map[string]string)
	}
	m.metadataPaths[record.RepositoryUID] = path
	return nil
}

func (m *Manager) RepositoryPath(record *RepositoryRecord) string {
	return VersionPath(m.root, record.Project, record.TargetArch, record.BuildName, record.RepositoryUID)
}

func repositoryContentURL(record *RepositoryRecord) string {
	return "/repositories/" + record.Project + "/builds/" + record.BuildName + "/" + record.RepositoryUID + "/"
}

func VersionPath(root, project, arch, buildName, uid string) string {
	return filepath.Join(root, "repositories", project, arch, "history", buildName, "steps", uid)
}

func (m *Manager) metaPath(uid string) string {
	return m.metadataPaths[uid]
}

func (m *Manager) recordMetaPath(record *RepositoryRecord) string {
	return filepath.Join(m.root, "repositories", record.Project, record.TargetArch,
		"history", record.BuildName, ".records", record.RepositoryUID+".json")
}

func cloneRepository(in *RepositoryRecord) *RepositoryRecord {
	if in == nil {
		return nil
	}
	data, _ := json.Marshal(in)
	var out RepositoryRecord
	_ = json.Unmarshal(data, &out)
	return &out
}

func ResponseFor(record *RepositoryRecord) RepositoryResponse {
	response := RepositoryResponse{
		RepositoryUID: record.RepositoryUID,
		State:         record.State,
		Attempt:       record.Attempt,
		ContentURL:    record.ContentURL,
		Failure:       record.Failure,
		CreatedAt:     record.CreatedAt,
		UpdatedAt:     record.UpdatedAt,
		CompletedAt:   record.CompletedAt,
	}
	if record.State == RepositoryCreating {
		response.PollAfterSeconds = 5
	}
	if record.State == RepositoryReady {
		response.Warnings = record.Warnings
	}
	return response
}
