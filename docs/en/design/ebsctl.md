# ebsctl Command-Line Client Design

[中文](../../zh/design/ebsctl.md) | English

## 1. Purpose and goals

`ebsctl` is the EulerMaker command-line client for users and operators. It follows familiar `kubectl` interaction patterns and exposes only EulerMaker resources and operations. It has no control loop, direct etcd or Elasticsearch access, or internal mTLS identity.

The initial design targets the following capabilities.

- Authenticate through `ebs-gateway` and operate on `ebs/v1` resources.
- Store the service address, current user and default Project in a context.
- Support get, list, create, replace, patch, delete and watch according to server capabilities.
- Accept YAML/JSON and produce table, wide, yaml, json and name output.
- Provide stable behavior for interactive terminals, scripts and CI.

Plugins, port forwarding, remote exec, resource editors and full kubectl compatibility are outside the initial scope. Command, configuration and output compatibility applies within `ebsctl`.

Proposed binary and Go module layout

```text
tools/ebsctl/
├── cmd/ebsctl/
│   └── main.go
└── pkg/
    ├── cli/          # Command assembly, argument validation and exit codes
    ├── config/       # Contexts and credential files
    ├── client/       # Gateway HTTP client
    ├── resource/     # Resource mapping, codecs and request construction
    ├── printer/      # Table, YAML, JSON and name output
    └── stream/       # Watches and reconnection
```

## 2. Access architecture

```text
User / CI
   |
   v
 ebsctl
   `-- Login, resource CRUD, list/watch --> ebs-gateway --> ebs-apiserver
```

All initial requests go to the Gateway selected by the current context. The client never directly contacts API Server, Artifact Manager or other internal services. Log viewing and artifact lookup and download are future features outside the initial command and configuration model.

## 3. Command model

### 3.1 General syntax

```text
ebsctl [global flags] <command> [resource] [name] [command flags]
```

| Global flag | Meaning |
| --- | --- |
| `--config` | Configuration file, default `$HOME/.config/ebs/config.yaml` |
| `--context` | Override the current context |
| `-p, --project` | Override the default Project |
| `-n, --namespace` | Equivalent to `-p, --project`. The last occurrence wins. |
| `--gateway` | Override the Gateway address for this invocation without saving it |
| `--request-timeout` | Ordinary HTTP timeout, default `30s`. Watches have no such overall timeout. |
| `--insecure-skip-tls-verify` | Skip TLS verification for testing only, subject to the credential restrictions below |
| `--verbose` | Print diagnostics without passwords, tokens or sensitive response fields |

Command and resource names are case-insensitive. Output preserves API Kind spelling. Resources support singular, plural and fixed short names.

| Resource | Singular/plural | Short name | Scope |
| --- | --- | --- | --- |
| Project | `project/projects` | `proj` | Cluster |
| Config | `config/configs` | `cfg` | Cluster |
| Snapshot | `snapshot/snapshots` | `snap` | Project |
| Build | `build/builds` | `build` | Project |
| Job | `job/jobs` | `job` | Project |
| BuildInfo | `buildinfo/buildinfos` | `bi` | Project |
| BuildGraph | `buildgraph/buildgraphs` | `bg` | Project |
| RpmRepo | `rpmrepo/rpmrepos` | `repo` | Project |

The initial client compiles a static resource table without Kubernetes discovery. Update the table when adding resources. Report unknown `apiVersion` or Kind values without guessing paths.

Config supports get/list/create/replace/patch. `-p/-n` leaves its cluster path unchanged. Watches are unavailable. All Config operations require Ops or Admin. Updates retain the latest `metadata.resourceVersion`. The CLI disables deletion for every Config. See [Gateway design](ebs-gateway.md) for built-in object protection.

### 3.2 Login and contexts

```bash
ebsctl login https://ebs.example.com --token-stdin < /secure/path/personal-token

ebsctl config get-contexts
ebsctl config use-context production
ebsctl config set-project openeuler-mainline
ebsctl logout
```

`login` requires `--token-stdin`. Username/password login, interactive passwords and plaintext `--token` arguments are unavailable. Create a personal access token in the console's account settings, then supply it through a protected file or pipe. Use `--context-name` to name the context or let the client derive it from the Gateway host.

`logout` removes only the local token for the current context. The server credential remains valid. JWTs retain their original expiry. Revoke PATs separately in personal settings. CI can inject a token through `EBS_TOKEN`, which overrides the file without persisting the supplied token.

#### Personal access token login

Users can have up to five active PATs with a default lifetime of 365 days. See [Personal access credentials](ebs-gateway.md#personal-access-credentials) for the contract. The CLI has no OAuth browser redirects, token exchange, refresh tokens or credential management commands.

- Require `--token-stdin`. Reject `--username`, `--password-stdin`, `--password` and `--token`. Read at most 4096 bytes. Strip trailing line endings and reject empty input, embedded newlines and multiple credentials.
- Call `POST /auth/check` with the credential and an empty body. Before saving a context, require `authenticated=true`, `identity.type=user`, a valid username, exactly one valid role and a future RFC 3339 `expiresAt`. Reject Runner and Service tokens. Accept valid user JWTs, but never infer identity or permissions from unverified token data or local JWT parsing.
- Keep `credentials.<context>.token` and `EBS_TOKEN` without changing the configuration version. Set the username from `/auth/check`. Send the same Bearer PAT on subsequent requests without exchanging it for a JWT or refreshing it.
- Keep PATs out of stdout, diagnostics and errors. Use directory mode 0700, file mode 0600 and atomic saves. Preserve contexts and credentials on failure. Login requires verified HTTPS and rejects HTTP and `--insecure-skip-tls-verify`. Apply the same checks when sending saved or environment-supplied PATs. Existing development JWT behavior remains unchanged.
- Configure private CAs through `--certificate-authority` and override the verified name with `--tls-server-name` when needed. Disable automatic redirects and require the configured Gateway origin to prevent credential forwarding and HTTP downgrades. For `/auth/check` errors show only HTTP status and omit the raw body.
- Never retry `/auth/check` anonymously. Resource requests follow the allowlist in Section 6.1. On 401 prompt for credential replacement or login without deleting stored credentials or deriving new ones. Neither 403 nor 503 implies expiry. Reauthenticate watches on reconnect without silent downgrade.

Tests cover stdin, removed flag rejection, input limits, PAT and user JWT login, rejection of machine identities, trusted usernames, expiry and revocation, TLS restrictions, preserving settings on failed validation, environment reuse, local logout, redaction and anonymous retry boundaries.

### 3.3 Resource queries

```bash
ebsctl get projects
ebsctl get projects --mine
ebsctl get jobs -p openeuler-mainline
ebsctl get job build-kernel -p openeuler-mainline -o yaml
ebsctl get jobs -l package=kernel --field-selector status.phase=Running
ebsctl get jobs --watch
```

`get <resource>` lists a collection. `get <resource> <name>` retrieves one object. Project-scoped resources require a Project from `--project` or the current context. Fail before sending a request if unavailable. Project itself ignores the default Project. `ebsctl` exposes no Runner reads, lists, watches or writes.

Supported options

- `-o table|wide|yaml|json|name` selects output. The default remains `table` in terminals and pipes regardless of TTY detection.
- `-l, --selector` maps to `labelSelector`.
- `--field-selector` maps to `fieldSelector`.
- `--limit` and `--continue` pass through to server pagination.
- `--mine` applies only to `get projects`. Obtain the trusted user through `/auth/check` and locally keep projects whose membership label assigns `owner` or `builder` to that user. This display filter provides no server access control.
- `-w, --watch` opens a watch.
- `--watch-only` omits the initial list and displays subsequent events.

Watch tables add an `EVENT` column. JSON and YAML output a complete WatchEvent per event. On normal timeout reconnect with the last `resourceVersion`. Relist after version expiry. User interruption returns 0. Unrecoverable authentication or protocol errors return nonzero.

`Config` reads support cluster-wide list/get for Ops and Admin only. Config does not support watch.

```bash
ebsctl get configs
ebsctl get cfg build-resource -o yaml
```

### 3.4 Creating and updating resources

These examples illustrate command syntax. Actual operations depend on the routes and permissions exposed by [Gateway](ebs-gateway.md).

```bash
ebsctl create -f project.yaml
ebsctl create -f manifests/
ebsctl replace -f job.yaml
ebsctl patch job build-kernel -p openeuler-mainline \
  --type merge --patch '{"spec":{"priority":100}}'
ebsctl delete job build-kernel -p openeuler-mainline
```

- `-f` accepts one file, a directory or `-` for stdin. Read only immediate `.yaml`, `.yml` and `.json` files in filename order.
- YAML may contain multiple objects separated by `---`. Each requires `apiVersion`, `kind` and `metadata.name`.
- Fill missing `metadata.namespace` for scoped objects from `--project` or context. Reject conflicts between file and command-line Project.
- `create` sends POST only. Existing objects cause conflicts.
- `replace` requires `metadata.resourceVersion` before PUT and protects concurrent changes.
- `patch --type merge --patch <JSON>` uses `application/merge-patch+json`. The initial design supports only merge patch. Reserve `-p` for global Project selection.
- `delete` prompts by default only for dangerous bulk operations. Delete a single named object directly. Require explicit `--all` for bulk deletion and support `--yes` to skip confirmation.

For `Config`, the CLI supports create, replace and patch. Deletion of non-built-in Config objects available through Gateway remains outside the CLI. Only Ops and Admin can read or write configuration.

```bash
ebsctl create -f config.yaml
ebsctl replace -f config.yaml
ebsctl patch cfg custom-config --type merge --patch '{"spec":{"content":"example: true"}}'
```

`ebsctl` has no `apply`. Use `create` and `replace` for declarative creation and replacement, or `patch` for partial changes.

### 3.5 Status and diagnostics

```bash
ebsctl describe job build-kernel -p openeuler-mainline
ebsctl wait job build-kernel -p openeuler-mainline \
  --for=jsonpath='{.status.phase}'=Succeeded --timeout=30m
ebsctl version
```

`describe` renders stable sections from the resource without inferring server events. Associated events require a future Event resource. `wait` performs GET then watches for the condition, resuming from the last version after interruption. Initial conditions include `condition=<type>`, `delete` and restricted JSONPath equality.

`version` displays the client version. With `--server` it also requests Gateway health and API version information. If a version endpoint is unavailable, report connectivity alone without substituting the client version.

## 4. Configuration and credentials

Configuration format

```yaml
apiVersion: config.ebs/v1
kind: Config
currentContext: production
contexts:
  production:
    gateway: https://ebs.example.com
    user: alice
    project: openeuler-mainline
    tls:
      caFile: /home/alice/.config/ebs/ca.pem
      serverName: ebs.example.com
credentials:
  production:
    token: <access-token>
```

- Require `0700` on the configuration directory and `0600` on files containing tokens. Reject excessive permissions and show remediation guidance.
- Use a temporary file, fsync and rename to protect saves against concurrent writes and crashes.
- Never save passwords or print Authorization headers in diagnostics or errors.
- `EBS_TOKEN` and `EBS_GATEWAY` override the context for CI.
- A single restricted configuration file can hold the initial settings. Separate CA and token storage is a possible enhancement.
- Persist `--insecure-skip-tls-verify` only through explicit config set. Warn when enabled.

Precedence from highest to lowest is command flags, environment, named context, current context and built-in defaults. URLs require `http` or `https`. Reject userinfo, fragments and nonempty queries.

## 5. Output and scripting

### 5.1 Standard output

- Send only results to stdout. Write prompts, progress and diagnostics to stderr.
- `-o json` emits a single valid JSON object and preserves List structure.
- `-o yaml` preserves API fields without locally computed values.
- `-o name` emits `resource/name` without repeating the Project for scoped resources.
- Tables target human readers. Scripts should use JSON, JSONPath or name output.
- `--no-headers` applies only to tables.

| Resource | Default columns |
| --- | --- |
| Project | NAME, DISPLAY NAME, PHASE, AGE |
| Snapshot | NAME, PHASE, AGE |
| Build | NAME, PHASE, SNAPSHOT, AGE |
| Job | NAME, PHASE, STAGE, RUNNER, AGE |
| BuildInfo | NAME, STATUS, AGE |
| BuildGraph | NAME, AGE |
| RpmRepo | NAME, STATUS, AGE |
| Config | NAME, AGE |

### 5.2 Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Success or normal user interruption of a watch |
| `1` | Server business error, partial batch failure or failed wait |
| `2` | Invalid arguments, configuration or input object |
| `3` | Authentication failure or expired login |
| `4` | Network, TLS, timeout or service availability error |
| `5` | Optimistic locking or field conflict |

Bulk `-f` processing continues across independent objects by default and summarizes failures. Any failure returns 1. `--fail-fast` stops at the first failure. Errors on stderr include resource, name, HTTP status, server error code, message and requestID when available. Never echo sensitive request bodies.

## 6. Client internals

### 6.1 Request flow

```text
Command
  -> Config resolution
  -> Resource mapping and validation
  -> Request builder
  -> Authentication transport
  -> Retry transport
  -> Gateway
  -> Decoder
  -> Printer
```

Ordinary GET requests allow bounded exponential backoff with jitter on network errors, 429 and 503. Honor `Retry-After`. Never automatically retry non-idempotent POST. Retry PUT, PATCH or DELETE only when definitely unsent. Report uncertain results so the user can reread the object.

Use Gateway HTTP status to determine authentication failures. Never rely on unverified token content.

- For ordinary `get` or `describe` reads of Project, Snapshot, Build, Job, BuildInfo or RpmRepo, a token-authenticated 401 triggers a warning and login instructions on stderr. Retry once anonymously with the same path and query, removing the authentication header for that retry only.
- Return normal output and 0 on successful anonymous retry. Otherwise return the error directly without further network or status retries.
- Never downgrade writes, Watch or `wait` (including initial GET/LIST and relists), `--mine` or protected access. Config reads require operator privileges.
- Treat 403 as permission denial without inferring expiry or retrying anonymously. Return 401 directly if the original request had no token.
- On 401 recommend `ebsctl login`. Never silently log in with a password, remove saved tokens or change environment variables or context. Anonymous retries use a temporary client copy that preserves original credentials.
- Keep warnings on stderr and tokens out of messages to protect machine-readable JSON/YAML on stdout.

Generate `X-Request-ID` for every request and show the server requestID in errors. Limit HTTP response body reads. Stream watch events outside the general JSON buffer.

### 6.2 Serialization

Reuse the API Go types from the matching `ebs-apiserver` version. Register GVK through the runtime Scheme. Check unknown input fields. `--validate=false` skips only local schema checks. Server validation always applies.

Preserve integer precision during YAML-to-JSON conversion. Exclude IAM credentials, passwords and complete tokens from output. If Secret-like resources are introduced, printers should redact them by default.

### 6.3 Concurrency and cancellation

All network operations receive the root `context.Context`. The first SIGINT cancels current requests and closes streams. A second exits immediately. One printer goroutine writes stdout to avoid interleaving objects.

## 7. Compatibility

- Negotiate formats through `apiVersion` independently of binary versions.
- Adding JSON fields is backward compatible. Removing fields or changing semantics requires a new API version.
- Login uses `--token-stdin` exclusively without username/password flags.
- Tables may gain columns. Existing names and meanings remain stable within a CLI major version.
- Configuration has its own `apiVersion`. Read old versions before atomic migration and retain backups when downgrade is unavailable.

## 8. Development stages

### 8.1 MVP

1. Configuration, login, logout and secure token storage.
2. Static resource table and get/create/replace/patch/delete.
3. Table, JSON, YAML and name output, selectors and pagination.
4. Project-scoped Job watches.
5. Single-binary releases for Linux amd64/arm64.

### 8.2 Future capabilities

- Shell completion and manual pages.
- OS keyring storage.
- Log viewing and artifact queries and downloads.
- Event resources and enhanced describe.
- Windows and macOS builds and signing.

## 9. Test requirements

| Area | Required coverage |
| --- | --- |
| Configuration | Context priority, 0600 permissions, atomic writes, environment overrides and corruption |
| Authentication | PAT and user JWT login, token redaction, 401, logout, token-stdin and rejection of removed password flags |
| Mapping | Singular, plural and short names, Project routes, unknown GVK and namespace conflicts |
| CRUD | JSON/YAML, multiple documents, stdin, resourceVersion conflicts, merge patch and batch summaries |
| Output | Table columns, valid JSON/YAML, name output and stdout/stderr separation |
| Watch | BOOKMARK, reconnect, relist after 410, cancellation, slow consumers and local rejection of unsupported watches |
| Security | TLS CA, insecure warnings, URL validation, redaction and response limits |
| Compatibility | New response fields, legacy configuration migration and API version mismatch |

Use real Gateway and API Server instances for end-to-end tests. Cover project creation after login, Job creation and watching, Config administration by Ops, denied Config reads by ordinary users and rejection of unauthorized writes and protected access.
