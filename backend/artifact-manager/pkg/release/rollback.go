package release

import (
	"net/http"
	"os"
	"path/filepath"

	"artifact-manager/pkg/fileutil"
	"artifact-manager/pkg/repository"
)

// RollbackBuild fences the deleted build before changing its current pointer.
// Retrying after a lost response is safe; a different current build is never overwritten.
func (m *Manager) RollbackBuild(project, build, arch, previous string) (bool, error) {
	if !validIdentifier(project) || !validIdentifier(build) || !validIdentifier(arch) ||
		(previous != "" && (!validIdentifier(previous) || previous == build)) {
		return false, &Error{Code: "InvalidRequest", Status: http.StatusBadRequest}
	}
	done, err := m.StopBuild(project, build)
	if err != nil || !done {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cleaningBuilds[build] {
		return false, nil
	}
	if record, err := m.recordLocked(build); err != nil {
		return false, err
	} else if record != nil && (record.Project != project || record.TargetArch != arch) {
		return false, &Error{Code: "ReleaseIdentityConflict", Status: http.StatusConflict}
	}
	dir, err := fileutil.OpenDirectory(m.root, "repositories", project, arch)
	if err != nil {
		return false, releaseStorageError()
	}
	if dir == nil {
		if previous == "" {
			return true, nil
		}
		return false, &Error{Code: "RollbackReleaseUnavailable", Status: http.StatusConflict}
	}
	defer dir.Close()
	current, err := dir.Readlink("current")
	if err != nil && !os.IsNotExist(err) {
		return false, releaseStorageError()
	}
	target := ""
	if previous != "" {
		target = "releases/" + previous
	}
	if current != "releases/"+build && current != target {
		return false, &Error{Code: "ReleaseCurrentConflict", Status: http.StatusConflict}
	}
	if previous != "" {
		record, err := m.recordLocked(previous)
		if err != nil {
			return false, err
		}
		if record == nil || record.State != ReleaseReady || record.Project != project || record.TargetArch != arch ||
			m.cleaningBuilds[previous] || m.running[previous] {
			return false, &Error{Code: "RollbackReleaseUnavailable", Status: http.StatusConflict}
		}
		if err := repository.CheckBuildActive(m.root, project, previous); err != nil {
			return false, releaseStopError(err)
		}
		info, err := dir.Stat(filepath.Join(target, "repodata", "repomd.xml"))
		if err != nil || !info.Mode().IsRegular() {
			return false, &Error{Code: "RollbackReleaseUnavailable", Status: http.StatusConflict}
		}
	}
	if current != target {
		if target == "" {
			if err := dir.Remove("current"); err != nil && !os.IsNotExist(err) {
				return false, releaseStorageError()
			}
		} else {
			temporary := ".current-" + fileutil.NewID("r")
			if err := dir.Symlink(target, temporary); err != nil {
				return false, releaseStorageError()
			}
			if err := dir.Rename(temporary, "current"); err != nil {
				_ = dir.Remove(temporary)
				return false, releaseStorageError()
			}
		}
	}
	// Sync even on retries: the previous attempt may have failed after the rename.
	f, err := dir.Open(".")
	if err != nil {
		return false, releaseStorageError()
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return false, releaseStorageError()
	}
	return true, nil
}
