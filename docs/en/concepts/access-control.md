# Identity and Permissions

[中文](../../zh/concepts/access-control.md) | English

Identity establishes who is calling; permissions establish which operations they may perform on which resources. Gateway authenticates and authorizes users and machines accessing EulerMaker resources.
Reading public build information and modifying a project require different permissions. Public visibility does not imply public write access.

## Users and project members

Users log in with local passwords or OAuth and have User, Ops, or Admin roles. Ops/Admin handle operations or account administration, but project operations still follow specific owner/builder rules. These roles do not automatically grant write access to every project.

| Operation | Main permission boundary |
| --- | --- |
| Read public project and build resources | Public reads allowed; supplied Tokens must still be valid |
| Modify project configuration (spec) | Project owner |
| Manage members, labels and annotations | Project owner; some fields also require Ops/Admin |
| Create or abort builds, abort jobs, watch project jobs | Project owner or builder |
| Delete builds | Project owner, subject to resource state and other conditions |
| Manage user project quotas | Admin login JWT |

This table summarizes the main rules, not all interface-specific field and identity checks. Ordinary users cannot bypass them by rewriting status or ownership labels.

## Personal access tokens

Personal access tokens (PATs) support CLI and automation clients through Bearer authentication to Gateway, using the owner's current roles and project permissions.
Account settings support creation, listing, and revocation. Plaintext is returned only once after successful creation.

Each user may have at most five active tokens. The default lifetime is 365 days, configurable from 1 to 730 days.
PATs may list or revoke the user's tokens, but cannot create new ones, change passwords, or call User PUT/PATCH administration endpoints.
They also cannot be exchanged for browser login JWTs. ebsctl supports reading credentials from standard input to avoid placing them directly in command arguments.

## Machine accounts

MachineAccount has immutable types `runner` and `service`. Both exchange machine credentials for Tokens but serve different purposes.

- **Runner accounts** register execution machines, retrieve assigned tasks, and report status. Task operations are restricted by Runner ownership.
- **Service accounts** automate project operations within configured project scopes and permissions. Supported operations are `projects:update`, `builds:create`, and `builds:abort`.

Empty Service project scopes or permissions grant no corresponding resource-operation access.
The standalone scope `["*"]` selects all projects, cannot be mixed with specific names, and does not bypass permissions.
Gateway reads current authorization on every request, so changing account grants does not require recreating projects.

## Project-count quotas

User quotas limit owned Project counts. Newly registered users default to 20; existing users without a quota are unlimited.
Zero prevents new projects; removing the quota configuration removes the limit.

A project can have multiple owners. It counts once against each owner’s quota, never a builder’s. Assign another active owner before removing, demoting, disabling or deleting the last active owner. Quotas apply equally to Admin, Ops, and ordinary users. Exceeding the limit neither deletes existing projects nor prevents their builds.
These are currently soft quotas: concurrent creation and delayed query visibility may temporarily exceed limits.

Project-count quotas are neither CPU/memory quotas nor build-concurrency limits. Task resource matching follows [scheduling and execution](scheduling.md).

## Internal service boundaries

Users and external automation should access resource APIs through Gateway. API Server, storage services, and internal Artifact Manager repository APIs must run on controlled networks; user login alone does not protect all internal access.

Internal component certificate authentication is not equivalent to fine-grained authorization on every interface. File signing already performs live Job/Project checks; consult deployment documentation for other data-service authorization boundaries.
Never place credentials, private keys, or Tokens in public project fields, source manifests, or build logs.

## Next steps

- [Projects](projects.md)
- [Gateway usage](../../../backend/ebs-gateway/README.md)
- [ebsctl usage](../../../tools/ebsctl/README.md)
- Detailed rules: [Gateway design](../design/ebs-gateway.md)
