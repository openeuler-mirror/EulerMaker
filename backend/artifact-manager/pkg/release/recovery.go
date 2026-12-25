package release

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"artifact-manager/pkg/diagnostics"
	"artifact-manager/pkg/fileutil"
	"artifact-manager/pkg/repository"
)

var errInvalidReleaseContent = errors.New("invalid release content")

// Only confirmed absence or invalid content can justify changing a release on disk.
func isReleaseStorageError(err error) bool {
	return err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errInvalidReleaseContent)
}

func (m *Manager) recover(workTTL time.Duration) error {
	paths, err := fileutil.RepositoryMetadataPaths(m.root, "releases")
	if err != nil {
		return diagnostics.Wrap("index release records", err)
	}
	m.metadataPaths = paths
	now := time.Now().UTC()
	for name := range paths {
		record, err := m.readRecord(name)
		if err != nil {
			return diagnostics.Wrap("read release metadata", err)
		}
		if record == nil {
			continue
		}
		if err := m.recoverRecord(record, now); err != nil {
			return err
		}
		m.cacheActive(record)
	}
	return diagnostics.Wrap("clean expired release work", fileutil.CleanupRepositoryWork(m.root, "releases", now.Add(-workTTL)))
}

func (m *Manager) recoverRecord(record *ReleaseRecord, now time.Time) error {
	if record.State != ReleaseCreating && record.State != ReleasePrepared && record.State != ReleaseReady {
		return nil
	}
	if record.State == ReleasePrepared {
		if err := repository.CheckBuildActive(m.root, record.Project, record.BuildName); err != nil {
			var stopped *repository.Error
			if errors.As(err, &stopped) && stopped.Code == "BuildStopped" {
				return nil
			}
			return err
		}
	}
	index, err := readReleaseIndex(m.Path(record))
	if isReleaseStorageError(err) {
		return diagnostics.Wrap("read release index", err)
	}
	if err != nil || index.BuildName != record.BuildName || index.RequestDigest != record.RequestDigest {
		if record.State == ReleaseReady {
			record.State, record.UpdatedAt = ReleaseFailed, now
			record.Failure = &FailureInfo{Code: "ReleaseContentMissing", Message: "ReleaseContentMissing", Time: now}
			return m.persist(record)
		}
		if record.State == ReleasePrepared {
			return m.failPreparedRecovery(record, now)
		}
		return nil
	}
	digest := index.ReleaseDigest
	if record.State == ReleaseReady {
		// Ready releases need only an index check, not a full RPM digest calculation.
		if !validHash(digest) || record.ReleaseDigest != digest {
			record.State, record.UpdatedAt = ReleaseFailed, now
			record.Failure = &FailureInfo{Code: "ReleaseContentInvalid", Message: "ReleaseContentInvalid", Time: now}
			return m.persist(record)
		}
	} else {
		digest, err = digestReleaseDirectory(m.Path(record))
		if isReleaseStorageError(err) {
			return diagnostics.Wrap("compute release directory digest", err)
		}
		if err != nil || digest != index.ReleaseDigest ||
			(record.State == ReleasePrepared && digest != record.ReleaseDigest) {
			if record.State == ReleasePrepared {
				return m.failPreparedRecovery(record, now)
			}
			return nil
		}
	}
	if record.State == ReleaseCreating {
		record.State, record.ReleaseDigest, record.UpdatedAt = ReleasePrepared, digest, now
		if err := m.persist(record); err != nil {
			return err
		}
	}
	current := filepath.Join(m.releaseTargetDir(record), "current")
	if target, err := os.Readlink(
		current,
	); err == nil &&
		target == filepath.ToSlash(filepath.Join("releases", record.BuildName)) {
		record.State, record.UpdatedAt, record.CompletedAt = ReleaseReady, now, &now
		return m.persist(record)
	}
	return nil
}

func (m *Manager) failPreparedRecovery(record *ReleaseRecord, now time.Time) error {
	record.State, record.UpdatedAt = ReleaseFailed, now
	record.Failure = &FailureInfo{Code: "ReleaseContentInvalid", Message: "ReleaseContentInvalid", Time: now}
	return m.persist(record)
}

func readReleaseIndex(path string) (releaseIndex, error) {
	var index releaseIndex
	rootInfo, err := os.Lstat(path)
	if err != nil {
		return index, err
	}
	if !rootInfo.IsDir() {
		return index, errInvalidReleaseContent
	}
	indexPath := filepath.Join(path, ".release.json")
	indexInfo, err := os.Lstat(indexPath)
	if err != nil {
		return index, err
	}
	if !indexInfo.Mode().IsRegular() {
		return index, errInvalidReleaseContent
	}
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return index, err
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return index, errInvalidReleaseContent
	}
	return index, nil
}
