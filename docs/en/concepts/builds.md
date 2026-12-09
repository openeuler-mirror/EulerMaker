# Builds

[中文](../../zh/concepts/builds.md) | English

Build represents one build request for a project and target architecture. It records inputs such as package selection and publication policy.
The system creates source snapshots, orchestrates tasks, and aggregates results. One Build may involve multiple repositories, specs, and Jobs.

## Choosing a build type

| Type | Package selection | Use case |
| --- | --- | --- |
| `full` | All project packages | Establish or validate a complete package set |
| `incremental` | Select seeds from source changes against a baseline snapshot and historical failures, then advance using dependencies | Continuously update distribution packages |
| `specified` | Use specified packages as seeds, then advance using dependencies | Rebuild selected packages and affected packages |
| `single` | Build specs only in explicitly selected repositories, without expanding the project's downstream build set | Independently validate one or more packages |

single may select multiple packages; it does not mean exactly one package. Only single with exactly one selected package supports overriding the primary source ref using `ebs.io/git-ref`.
Selected package names come from project `packageRepos`, not final RPM filenames.

Incremental and specified builds initially select seeds and their direct downstream packages; newly selected downstream packages do not recursively become new seeds.
Further progress also depends on dependency resolution, available artifacts, and results. Input package count alone cannot predict Job count.

## Building and publishing

Non-single builds enable publication by default. Set `spec.publish=false` to build without updating the stable release endpoint.
single omits publish and does not create RpmRepo, generate a new process repository, or publish a release.

single uses the project's existing stable release endpoint and Bootstrap repositories for dependencies. It validates selected packages but does not replace distribution builds that progressively update a process repository.

## Related resources

| Resource | Question answered |
| --- | --- |
| Build | Which architecture, scope, and publication policy were selected? How far has the overall workflow progressed? |
| Snapshot | Which pinned source commits does this build use? |
| BuildInfo | Which specs are prepared, executing, or failed? What is blocking progress? |
| BuildGraph | What are the build dependencies? |
| Job | Which Runner owns an execution, and where are its results and logs? |
| RpmRepo | How far have process-repository generation and publication progressed? |

BuildInfo aggregates business results; Job records one execution. Logs and artifacts may still require uploading after the Job process exits.
A container exit code alone cannot establish completion of the entire Build.

## Interpreting build status

Build usually progresses through `Pending`, `Prepared`, and `Processing`, ending in `Success`, `Failed`, or `Aborted`.
Processing further distinguishes the `build` and `publish` stages.

Check these together:

- Build phase, stage, and conditions, particularly separate build and publication results.
- Per-spec preparation, build, and installation-validation results in BuildInfo.
- Related Job execution state, script results, and logs.

A non-single build may publish available results despite failed specs. After successful publication, Build can show `Success/publish` together with `BuildSucceed=False`.
This means publication completed, not that every package succeeded.

Distinguish installation-validation failures from compilation failures too. The UI may show a successful build with failed installation validation, while the backend retains the specific installation result and diagnostics.

## Waiting, aborting, and retrying

Waiting may occur during source resolution, dependency preparation, scheduling, uploading, or publication. For prolonged stalls, trace from Build conditions and package results to determine whether there are no runnable tasks, no eligible Runners, or an unfinished execution.

Request aborts through supported build/task interfaces; controllers and Runners then converge toward stopping. Acceptance does not mean all containers and uploads stop immediately.
Starting a new Build determines inputs again; it is different from retrying a task under the same snapshot.

## Next steps

- [Scheduling and execution](scheduling.md)
- [Artifacts and repositories](artifacts.md)
- Implementation details: [Build Controller](../design/controller-manager~build-controller.md), [BuildInfo Controller](../design/controller-manager~buildinfo-controller.md)
