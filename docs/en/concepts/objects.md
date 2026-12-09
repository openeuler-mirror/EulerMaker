# Resources and Objects

[中文](../../zh/concepts/objects.md) | English

EulerMaker represents projects, build requests, source snapshots, and execution tasks as resources. An object is an instance of a resource type, such as a Build in project `demo`.

## Object structure

Resources generally contain the following parts, although not every resource has every field.

| Field | Meaning |
| --- | --- |
| `apiVersion`, `kind` | API version and resource type |
| `metadata` | Name, UID, scope, labels, annotations, version, and other metadata |
| `spec` | Configuration or requested inputs, such as build architecture and package selection |
| `status` | Current phase, results, and diagnostics recorded by the system |

Users submit inputs through supported interfaces; controllers and Runners update progress. Do not manually change status to mark failed tasks successful: state must remain consistent with artifacts, repositories, and child tasks.
Config and Script hold cluster-level configuration and executable scripts. RpmRepo primarily records repository-processing results; do not assume every resource permits arbitrary spec changes.

## Names, UIDs, and scope

Names locate objects; UIDs distinguish different instances with the same name. Deleting and recreating an object produces a different object. Old tasks or files must not simply be assigned to it.

Snapshot, Build, BuildInfo, BuildGraph, RpmRepo, and Job belong to a Project; their `metadata.namespace` is the project name.
Runner, Config, and Script are cluster-scoped. Project scope here is not a Kubernetes Namespace.

For example, a single Build within a project is accessed at:

```text
/apis/ebs/v1/projects/{project}/builds/{name}
```

Gateway routes and caller identity determine permitted operations. Internal API Server operations are not necessarily exposed externally.

## Labels and annotations

Labels identify, query, or match objects. Project ownership and classification, Runner pools, and Job package ownership have corresponding labels.
Annotations hold additional information not used for general label selection, such as Git-ref overrides for single builds.

System labels may affect permissions or scheduling and must not be changed as ordinary notes.
Possessing a label does not grant permissions: Gateway checks caller identity and which fields the caller may modify.

## Versions and concurrent updates

`metadata.resourceVersion` identifies an object's version. Updating with the version previously read detects changes made since that read.
On conflict, fetch the object again and inspect differences rather than overwriting another user or controller's changes with an old copy.

## Reconciliation and status

After a Build is submitted, controllers repeatedly read resources and perform necessary steps toward completion or failure. This continuous checking and advancement is called reconciliation.
Request acceptance, entry into Running, build-process exit, and availability of downloadable results happen at different times.

Resources with conditions use them to provide additional status reasons. Diagnose stalled work using phase, stage, conditions, and related resources together rather than one status string.
Status enums differ between resources: Build uses `Success`, while Job uses `Succeeded`.

## Deletion and cleanup

Some resources use finalizers to wait for related tasks to stop or files/repositories to be cleaned before deleting the object.
An object with a deletion timestamp that remains queryable usually has unfinished cleanup. Removing its finalizer directly may bypass cleanup and leave files or running tasks behind.

Aborting and deleting a build are different operations. Abort stops business execution; deletion also involves retention and related-resource cleanup. Gateway currently exposes no Project deletion endpoint.

## Next steps

- [Projects](projects.md)
- [Builds and status](builds.md)
- Fields and rules: [data models](../design/data-models.md), [label conventions](../../zh/design/labels.md)
