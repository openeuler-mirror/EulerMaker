package v1

const (
	ProjectOwnerUserLabel        = "ebs.io/owner-user"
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
)

const (
	ProjectTypeCommunity = "community"
	ProjectTypePersonal  = "personal"
	BuildPurposeGating   = "gating"
)

const (
	// ProjectArtifactsAnnotation selects the Artifact Manager instance for a Project and its Jobs.
	ProjectArtifactsAnnotation = "ebs.io/artifacts"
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
