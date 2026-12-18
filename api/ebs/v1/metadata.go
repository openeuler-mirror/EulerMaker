package v1

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	ProjectMemberUserLabelPrefix = "ebs.io/member-user."
	ProjectTypeLabel             = "ebs.io/project-type"
	BuildPurposeLabel            = "ebs.io/build-purpose"
	RunnerPoolLabel              = "ebs.io/pool"
	RunnerDedicatedTaint         = "ebs.io/dedicated"
	BuildTargetArchLabel         = "ebs.io/target-arch"
	BuildTypeLabel               = "ebs.io/build-type"
	JobBuildNameLabel            = "ebs.io/build-name"
	JobSpecNameLabel             = "ebs.io/spec-name"
	JobPackageNameLabel          = "ebs.io/package-name"
	JobRetentionPeriodLabel      = "ebs.io/job-retention-period"
)

const (
	ProjectTypeCommunity = "community"
	ProjectTypePersonal  = "personal"
	ProjectMemberOwner   = "owner"
	ProjectMemberBuilder = "builder"
	BuildPurposeGating   = "gating"
)

const (
	// ProjectArtifactsAnnotation selects the Artifact Manager instance for a Project and its Jobs.
	ProjectArtifactsAnnotation = "ebs.io/artifacts"
	// ProjectJobRetentionPeriodAnnotation is copied to the Job label at dispatch, not read during cleanup.
	ProjectJobRetentionPeriodAnnotation = JobRetentionPeriodLabel
	// BuildGitRefAnnotation overrides the source ref for a single-package Build.
	BuildGitRefAnnotation = "ebs.io/git-ref"
	// JobGitCommitAnnotation records the resolved commit of the Job's main package repository.
	JobGitCommitAnnotation = "ebs.io/git-commit"
	// JobArchiveActionAnnotation is owned by the archive lifecycle API.
	JobArchiveActionAnnotation = "ebs.io/job-archive-action"
)

const (
	BuildInfoCleanupFinalizer = "ebs.io/buildinfo-cleanup"
	RpmRepoCleanupFinalizer   = "ebs.io/rpmrepo-cleanup"
	BuildCleanupFinalizer     = "ebs.io/build-cleanup"
	JobArchiveFinalizer       = "ebs.io/job-archive"
	JobCleanupFinalizer       = "ebs.io/job-cleanup"
)

func IsProjectMemberRole(role string) bool {
	return role == ProjectMemberBuilder || role == ProjectMemberOwner
}

// ParseJobRetentionPeriod accepts whole hours or 24-hour days, with no sign or leading zeros.
func ParseJobRetentionPeriod(value string) (time.Duration, error) {
	unit := time.Hour
	number, ok := strings.CutSuffix(value, "h")
	if !ok {
		unit = 24 * time.Hour
		number, ok = strings.CutSuffix(value, "d")
	}
	n, err := strconv.ParseUint(number, 10, 64)
	if !ok || err != nil || strings.HasPrefix(number, "0") {
		return 0, fmt.Errorf("must be a positive integer without leading zeros followed by h or d, e.g. 12h or 30d")
	}
	if n > math.MaxInt64/uint64(unit) {
		return 0, fmt.Errorf("retention period exceeds the maximum duration")
	}
	return time.Duration(n) * unit, nil
}
