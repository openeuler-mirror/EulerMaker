# Artifacts and Repositories

[中文](../../zh/concepts/artifacts.md) | English

EulerMaker stores build files separately from resource state. Job and BuildInfo record execution results; Artifact Manager stores logs, RPMs, and repository contents.
Generating files, completing uploads, producing an installable repository, and publishing a release are separate steps.

## Logs and upload manifests

Runner uploads logs and build artifacts to Artifact Manager. Logs are viewable during execution; artifacts become usable by later stages after upload and required processing complete.

A Job Manifest records an execution's uploaded file set and completion state. This upload manifest is unrelated to the `.ebs-sources.yaml` source manifest in a repository.
Downstream stages can generate repositories from a definitive file set only after sealing. One newly visible file does not establish that all results are complete.

## Three kinds of RPM repositories

| Repository | Source | Purpose |
| --- | --- | --- |
| Bootstrap repository | External repositories configured on the project | Supply the initial toolchain and build dependencies |
| Process repository | Sealed artifacts and build baseline | Support dependency resolution and installation for subsequent tasks in this build |
| Release repository | Process-repository results passed through publication | Provide a stable DNF endpoint for consumers |

Source Git repositories are distinct from these RPM repositories. Git commit readiness cannot replace readiness of RPM metadata and dependency files.

## Process repositories and RpmRepo

Non-single builds use RpmRepo to track repository state. Artifact Manager materializes input artifacts into immutable physical process-repository versions.
Subsequent tasks use completed versions rather than file sets still being modified.

RpmRepo is a record of generation and publication state, not an RPM directory itself. Diagnose resource state, repository metadata, and file accessibility separately.

## Releases

Publication creates a release version and switches the stable endpoint, typically this Artifact Manager path:

```text
/repositories/{project}/{arch}/
```

The same stable address can point to different release versions, so it is not an immutable address for a historical build.
For traceability, use Build, RpmRepo, and physical-version information together. Deployment configuration controls historical-version retention.

single creates neither process repositories nor releases; non-single builds may disable publication. Check build and publication success separately; see [builds](builds.md).

## Two kinds of signing

**RPM signing** signs final RPM packages during upload-manifest sealing according to server configuration. Process repositories and releases consume the processed artifacts without signing them again on every materialization.

**Build-stage file signing** signs EFI files, kernel modules, or IMA files during the build. A build-side client requests Artifact Manager through a Job-specific Runner proxy, and Signatrust performs signing.
It is enabled independently of RPM signing and does not require service credentials inside build containers.

Both require deployment-provided keys and configuration. Build-stage signing additionally requires correct ownership of a running Job and a community project.
End-to-end acceptance with real files must still occur in the target signing environment.

## Retention and deletion

Build completion does not immediately delete logs or artifacts. Resource archival, build deletion, and release-history policies separately affect queryable records and file lifecycles.
Deleting a build involves stopping in-flight operations and cleaning related resources. Do not replace system cleanup with direct removal of shared directories or database records.

Back up Artifact Manager's persistent directory separately. Successful status in the resource database cannot restore lost RPM or log contents.

## Next steps

- [Build status](builds.md)
- [Artifact Manager usage](../../../backend/artifact-manager/README.md)
- [File-signing deployment](../../../deploy/kubernetes/README.md#82-可选配置构建阶段文件签名)
