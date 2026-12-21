//go:build ignore

package main

import (
	"strings"

	"k8s.io/apimachinery/pkg/runtime"

	ebsv1 "ebs-api/ebs/v1"
)

var bearer = []object{{"BearerAuth": []string{}}}
var optionalBearer = []object{{}, {"BearerAuth": []string{}}}

func operations() object {
	paths := object{}
	oauthOperations(paths)
	personalCredentialOperations(paths)
	auth := func(method, path, id, summary, description, input, output, code string, security []object) {
		op := operation(id, "Authentication", summary, description, security, ref(output), code)
		if input != "" {
			op["requestBody"] = body(ref(input), true)
		}
		if code == "204" {
			op["responses"].(object)[code] = object{"description": "Password changed; no response body."}
		}
		add(paths, path, method, op)
	}
	auth("post", "/auth/register", "registerUser", "Register a user", "Anonymous password registration; returns the username, not a token. Returns 403 when OAuth is enabled.", "RegisterRequest", "RegisteredUser", "201", []object{})
	auth("post", "/auth/login", "login", "Obtain a user token", "Anonymous password login. Response must not be cached. Returns 403 when OAuth is enabled, including during provider outages.", "LoginRequest", "LoginResponse", "200", []object{})
	auth("post", "/auth/machine-token", "obtainMachineToken", "Obtain a machine token", "Requires MachineAccount Basic credentials. Runner accounts send a runner name; service accounts send an empty object. The stored account type determines the token identity. Service tokens carry identity only; each resource request checks current MachineAccount projects and permissions. Empty grants allow token exchange but no resource operations. Invalid or missing account type in the IAM response returns 503.", "MachineTokenRequest", "MachineTokenResponse", "200", []object{{"MachineBasic": []string{}}})
	auth("post", "/auth/check", "checkToken", "Check a token", "Accepts user, Runner and service Bearer tokens. No request body. User tokens require a matching, enabled User with the same scope; missing, disabled or mismatched users return 403. Runner tokens require no account lookup. Service tokens require a live MachineAccount with matching name and service type. Deleted service accounts return 401; recreating a service account with the same name makes unexpired tokens valid again. IAM failures return 503. Does not grant resource permissions.", "", "CheckResponse", "200", bearer)
	auth("put", "/auth/users/{name}/password", "changePassword", "Change your password", "Requires a User login JWT, not a PAT. Only the user named in the path may change their password; current password is required.", "PasswordRequest", "", "204", bearer)
	auth("post", "/auth/machineaccounts", "registerMachineAccount", "Register a machine account", "Admin only. The secret is supplied by the caller and is never returned.", "MachineRequest", "RegisteredMachine", "201", bearer)
	check := paths["/auth/check"].(object)["post"].(object)
	check["description"] = check["description"].(string) + " User PATs are also accepted, including with OAuth-only login. Returns the current User role and PAT expiry; invalid PATs return 401 InvalidCredential and unavailable or malformed IAM responses return 503 CredentialServiceUnavailable. No JWT exchange or PAT authentication cache."
	for _, r := range []struct{ name, kind string }{{"users", "User"}, {"machineaccounts", "MachineAccount"}} {
		base := "/apis/iam.ebs/v1/" + r.name
		for _, named := range []bool{false, true} {
			path, kind := base, r.kind+"List"
			methods := []string{"get"}
			if named {
				path, kind = base+"/{name}", r.kind
				methods = append(methods, "delete", "put", "patch")
			}
			for _, method := range methods {
				op := operation(method+r.kind+map[bool]string{false: "List", true: ""}[named], "IAM", method+" "+kind,
					"Admin only. User reads include Admin accounts. Ordinary User updates may change permitted profile/scope fields and spec.quota. Admin User updates may change only spec.quota; all other fields must remain unchanged. Deleting Admin accounts and promoting users to Admin are forbidden. Missing quota or projects means unlimited, zero prevents new ownership, and registration explicitly sets 20. Quota values are validated by apiserver. The last active owner of any Project cannot be disabled or deleted. Credentials are managed through /auth. Both runner and service MachineAccounts allow spec.tokenTTLSeconds updates (300–86400 seconds); service accounts also allow spec.projects and spec.permissions updates. Type, metadata and credentials cannot be changed. Updates require the current resourceVersion; stale writes return 409. Token lifetime changes apply only to newly issued tokens; existing token expiry is unchanged. Updated grants apply to subsequent requests, including requests using existing tokens, without cancelling operations already accepted.",
					bearer, ref("ebs-api/iam/v1."+kind), "200")
				setResourceRequest(op, method, ref("ebs-api/iam/v1."+r.kind), false)
				if r.name == "machineaccounts" && (method == "put" || method == "patch") {
					op["description"] = "Admin only. Gateway forwards the original method, body, content type and query to apiserver without reading the account or rewriting PATCH. Apiserver validates immutable account type and metadata, token lifetime (300–86400 seconds), and service-only projects/permissions; credentials are preserved. Include the current UID and resourceVersion in PUT/merge patch, or JSON Patch tests, to protect against replacement and concurrent updates. Upstream errors are returned unchanged, including 409 for version conflicts and 422 for validation failures. Unknown fields follow apiserver fieldValidation behavior; use fieldValidation=Strict to reject them. Token lifetime changes affect newly issued tokens only; changed grants apply to subsequent requests."
				}
				if method == "put" && r.name == "users" {
					op["requestBody"] = body(ref("UserUpdate"), true)
				}
				if r.name == "users" && (method == "put" || method == "patch") {
					op["description"] = op["description"].(string) + " Requires an Admin login JWT; PATs are forbidden for all User updates."
				}
				if method == "get" && r.name != "users" {
					op["parameters"] = queryParameters(!named, false, true)
				}
				if r.name == "users" && !named {
					op["parameters"] = queryParameters(true, false, true)[2:]
				}
				describeFieldSelector(op, r.kind)
				add(paths, path, method, op)
			}
		}
	}
	for _, r := range []struct {
		name, kind       string
		scoped, readOnly bool
	}{
		{"projects", "Project", false, false},
		{"runners", "Runner", false, false},
		{"configs", "Config", false, false},
		{"scripts", "Script", false, false},
		{"builds", "Build", true, false},
		{"jobs", "Job", true, false},
		{"snapshots", "Snapshot", true, true},
		{"buildinfos", "BuildInfo", true, true},
		{"buildgraphs", "BuildGraph", true, true},
		{"rpmrepos", "RpmRepo", true, true},
		{"oldjobs", "Job", true, true},
	} {
		base := "/apis/ebs/v1/"
		if r.scoped {
			base += "projects/{project}/"
		}
		base += r.name
		for _, part := range []string{"list", "object", "status", "abort"} {
			if part == "status" && (r.name == "projects" || r.name == "configs" || r.name == "scripts" || r.name == "oldjobs") {
				continue
			}
			if part == "abort" && r.name != "builds" && r.name != "jobs" {
				continue
			}
			path, responseKind := base, r.kind+"List"
			if part != "list" {
				nameParam := "name"
				if r.name == "projects" {
					nameParam = "project"
				}
				if r.name == "runners" {
					nameParam = "runner"
				}
				path, responseKind = base+"/{"+nameParam+"}", r.kind
				if part != "object" {
					path += "/" + part
				}
			}
			methods := []string{"get"}
			if !r.readOnly {
				switch part {
				case "list":
					if r.name != "jobs" {
						methods = append(methods, "post")
					}
				case "object", "status":
					if r.name == "jobs" && part == "status" {
						methods = append(methods, "patch")
					} else if r.name != "builds" && r.name != "jobs" {
						methods = append(methods, "put", "patch")
					}
					if part == "object" && r.name != "projects" && r.name != "jobs" {
						methods = append(methods, "delete")
					}
				case "abort":
					methods = []string{"post"}
				}
			}
			for _, method := range methods {
				security, description := permissions(r.name, part, method)
				code := "200"
				if method == "post" && part == "list" {
					code = "201"
				}
				op := operation(method+strings.Title(r.name)+strings.Title(part), r.kind, method+" "+r.name+" "+part,
					description, security, resourceRef(responseKind), code)
				if method == "get" {
					params := queryParameters(part == "list", r.name == "jobs" && part == "list", true)
					if r.name == "jobs" && part == "list" {
						params = append(params, object{
							"name": "sortBy", "in": "query",
							"schema":      object{"type": "string", "enum": []string{"-status.startTime"}},
							"description": "Newest start time first, using creation time for unstarted Jobs and name ascending for ties. Use limit and continue without watch or resourceVersion. Restart pagination after HTTP 410.",
						})
						watchResponse(op)
					}
					op["parameters"] = params
				}
				setResourceRequest(op, method, resourceRef(r.kind), part == "abort")
				describeFieldSelector(op, r.kind)
				if part != "abort" && (method == "post" || method == "put") {
					mode := "Update"
					if method == "post" {
						mode = "Create"
					}
					if part == "status" {
						mode = "StatusUpdate"
					}
					op["requestBody"] = body(ref(r.kind+mode), true)
				}
				if part == "abort" && r.name == "jobs" {
					op["requestBody"] = body(ref("JobAbort"), true)
				}
				add(paths, path, method, op)
			}
		}
	}
	result := operation("getBuildResult", "BuildResult", "Read cumulative spec results for a published Build",
		"Anonymous callers and authenticated users may read a release by Build name. Runner and Service tokens are denied. "+
			"Returns 404 if the Build has not completed publication, is being deleted or has no saved result. "+
			"An inconsistent Build owner returns 502. An empty specResults object is a valid release result.",
		optionalBearer, resourceRef("BuildResult"), "200")
	result["parameters"] = queryParameters(false, false, false)
	add(paths, "/apis/ebs/v1/projects/{project}/buildresults/{name}", "get", result)

	op := operation("getRunnerJobs", "Runner", "List or watch assigned Jobs",
		"Runner tokens only; the path Runner name must match the token subject. User tokens (including Ops/Admin) and Service tokens are forbidden. Server fixes the Runner filter. "+
			"Watch requires authentication and uses newline-delimited Kubernetes WatchEvent JSON (ADDED/MODIFIED/DELETED/BOOKMARK/ERROR). "+
			"Runner watch permits one connection per Runner, timeoutSeconds 1–300. Resume with resourceVersion; restart List after 410.",
		bearer, resourceRef("JobList"), "200")
	op["parameters"] = queryParameters(true, true, false)
	watchResponse(op)
	add(paths, "/apis/ebs/v1/runners/{runner}/jobs", "get", op)
	add(paths, "/apis/ebs/v1/build-targets", "get", operation("getBuildTargets", "Config", "List available build targets",
		"Authenticated users only. Runner and Service tokens are not allowed. Uses authenticated rate limits. Returns distributions and architectures, not build images. Watch is not supported.", bearer, ref("BuildTargets"), "200"))
	add(paths, "/apis/ebs/v1/service-endpoints", "get", operation("getServiceEndpoints", "Runner", "Get Runner service addresses",
		"Runner token only. Returns all configured Runner endpoints, not management internalURL. Watch requests return 403; other query parameters return 400.", bearer, ref("ServiceEndpoints"), "200"))
	return paths
}

func oauthOperations(paths object) {
	for _, route := range []struct{ method, path, id, summary, input, output, cookie string }{
		{"get", "/auth/providers", "oauthProviders", "List configured login methods", "", "OAuthProviders", ""},
		{"get", "/auth/oauth/{provider}/login", "oauthLogin", "Start OAuth authorization", "", "", ""},
		{"post", "/auth/oauth/{provider}/callback", "oauthCallback", "Verify a frontend OAuth callback", "OAuthCallbackRequest", "OAuthCallbackResponse", "login"},
		{"post", "/auth/oauth/register", "oauthRegister", "Create or confirm an OAuth account", "OAuthRegisterRequest", "OAuthLoginResponse", "register"},
	} {
		description := "OAuth is optional. Responses are no-store. Disabled OAuth endpoints return 404; providers returns an empty provider list."
		if route.cookie != "" {
			description += " Requires a same-origin JSON POST and encrypted HttpOnly Cookie. No Bearer token is needed. Body limit: 16 KiB. JWTs are returned directly, never via a redirect. Registration confirm only reads IAM; do not automatically replay create or authorization codes after unknown results."
		}
		if route.id == "oauthCallback" {
			description += " For registrationRequired, save registrationID, expiresAt and profile in sessionStorage before opening the registration page. Restore the form from sessionStorage; missing or expired context requires login again."
		}
		op := operation(route.id, "Authentication", route.summary, description, []object{}, ref(route.output), "200")
		responses := op["responses"].(object)
		for status := range errorResponses() {
			responses[status] = object{"description": "OAuth error. Inspect code; context expiry requires login again. Unknown registration outcomes must be confirmed without creating again.",
				"content": object{"application/json": object{"schema": ref("OAuthError")}}}
		}
		if route.input != "" {
			op["requestBody"] = body(ref(route.input), true)
		}
		if route.cookie != "" {
			op["parameters"] = []object{
				{"name": "Origin", "in": "header", "required": true, "schema": textSchema(), "description": "Must exactly match the configured public origin."},
				{"name": "__Host-ebs-oauth-" + route.cookie, "in": "cookie", "required": true, "schema": textSchema(), "description": "Opaque encrypted short-lived browser context. Not a business API credential."},
			}
		}
		if route.id == "oauthLogin" {
			delete(responses, "200")
			responses["302"] = object{"description": "Redirect to the configured provider and set a Secure HttpOnly SameSite=Lax login Cookie.", "headers": object{"Location": object{"schema": textSchema()}}}
			op["parameters"] = []object{{"name": "returnTo", "in": "query", "schema": textSchema(), "description": "Known frontend business route; defaults to /. External and authentication URLs are rejected."}}
		}
		add(paths, route.path, route.method, op)
	}
}

func personalCredentialOperations(paths object) {
	for _, route := range []struct{ method, path, id, description, schema, code string }{
		{"post", "/auth/credentials", "createPersonalCredential", "Requires a local or OAuth User login JWT; PAT, Runner and Service tokens are forbidden. Creates a credential for the authenticated user only. At most five active credentials; default lifetime 365 days, optionally 1–730 days. Returns the plaintext token once after a confirmed write. No automatic retry after an unknown write result: list, revoke the inaccessible credential, then explicitly create again.", "CreatedPersonalCredential", "201"},
		{"get", "/auth/credentials", "listPersonalCredentials", "User JWT or PAT. Lists only the caller's active credentials, sorted by creation time and ID, without tokens or hashes. No request body.", "PersonalCredentialList", "200"},
		{"delete", "/auth/credentials/{id}", "deletePersonalCredential", "User JWT or PAT. Revokes only the caller's credential; repeated deletion and self-revocation are supported. No request body. Subsequent requests and Watch reconnects require fresh authentication; already established Watch streams are not terminated.", "", "204"},
	} {
		op := operation(route.id, "Authentication", route.id, route.description+" Watch is forbidden. Responses use Cache-Control: no-store. Business failures use {code,error}: InvalidRequest (400), UserUnavailable (403), UserNotFound (404), CredentialLimitExceeded or CredentialConflict (409), CredentialServiceUnavailable (503). Internal authentication failures are not exposed.", bearer, ref(route.schema), route.code)
		if route.method == "post" {
			op["requestBody"] = body(ref("PersonalCredentialRequest"), true)
			op["requestBody"].(object)["description"] = "Strict JSON object, at most 64 KiB; unknown fields or oversized input return 400. Omit expiresInDays for the default; null is invalid."
		}
		if route.code == "204" {
			op["responses"].(object)["204"] = object{"description": "Credential is absent; no response body."}
		}
		add(paths, route.path, route.method, op)
	}
}

func operation(id, tag, summary, description string, security []object, schema object, code string) object {
	responses := object{code: object{"description": "Successful response.", "content": object{"application/json": object{"schema": schema}}}}
	for status := range errorResponses() {
		responses[status] = object{"$ref": "#/components/responses/" + status}
	}
	return object{
		"operationId": id,
		"tags":        []string{tag},
		"summary":     summary,
		"description": description,
		"security":    security,
		"responses":   responses,
	}
}

func errorResponses() object {
	responses := object{}
	for _, item := range []struct{ code, description string }{
		{"400", "Malformed request."},
		{"401", "Missing, invalid or expired credentials."},
		{"403", "Operation not permitted for this identity or object."},
		{"404", "Resource not found."},
		{"409", "Already exists or UID/resourceVersion/state conflict; read the latest object before retrying."},
		{"410", "Expired continue token or watch resourceVersion; restart List."},
		{"413", "Request body too large."},
		{"422", "Resource validation failed."},
		{"415", "Unsupported request content type."},
		{"429", "Rate or watch connection limit exceeded; honor Retry-After when present."},
		{"500", "Server failure; write outcome may be unknown."},
		{"502", "Upstream failure; write outcome may be unknown."},
		{"503", "Service temporarily unavailable."},
		{"504", "Upstream timeout; write outcome may be unknown."},
	} {
		responses[item.code] = object{"description": item.description + " Errors may have no body.",
			"content": object{"application/json": object{"schema": object{"anyOf": []object{
				ref("GatewayError"), ref("k8s.io/apimachinery/pkg/apis/meta/v1.Status"),
			}}}}}
	}
	return responses
}

func watchResponse(op object) {
	response := op["responses"].(object)["200"].(object)
	response["description"] = "JobList, or newline-delimited WatchEvent objects when watch=true (not a JSON array)."
	response["content"] = object{"application/json": object{"schema": object{"anyOf": []object{resourceRef("JobList"), ref("WatchEvent")}}}}
}

func body(schema object, required bool) object {
	return object{"required": required, "content": object{"application/json": object{"schema": schema}}}
}

func setResourceRequest(op object, method string, schema object, abort bool) {
	switch method {
	case "post", "put":
		if !abort {
			op["requestBody"] = body(schema, true)
			op["description"] = op["description"].(string) + " On creation, provide metadata.name and resource input fields; UID, generation and timestamps are server-managed. For PUT, start from the complete GET object and preserve server metadata, resourceVersion, apiVersion and kind. Ordinary updates do not change stored status; /status updates must preserve spec and metadata."
		}
	case "patch":
		op["requestBody"] = object{"required": true, "description": "Merge patch or JSON Patch. Include resourceVersion (or a JSON Patch test) for concurrent-write protection; ordinary updates cannot modify status.",
			"content": object{
				"application/merge-patch+json": object{"schema": object{"type": "object", "additionalProperties": true}, "example": object{"metadata": object{"resourceVersion": "<current-version>"}}},
				"application/json-patch+json":  object{"schema": object{"type": "array", "items": record(object{"op": textSchema(), "path": textSchema(), "value": object{}, "from": textSchema()}, "op", "path")}},
			}}
	case "delete":
		op["requestBody"] = body(ref("k8s.io/apimachinery/pkg/apis/meta/v1.DeleteOptions"), false)
		op["description"] = op["description"].(string) + " Use DeleteOptions.preconditions.uid and resourceVersion from the current object. Only single-object deletion is exposed."
		op["responses"].(object)["200"] = object{"description": "Deleted object or Kubernetes Status.", "content": object{"application/json": object{"schema": object{"anyOf": []object{schema, ref("k8s.io/apimachinery/pkg/apis/meta/v1.Status")}}}}}
	}
}

func permissions(resource, part, method string) ([]object, string) {
	read := method == "get"
	if resource == "configs" {
		return bearer, "Ops/Admin only. Built-in configs build-target, build-resource and services cannot be deleted."
	}
	if resource == "scripts" {
		if read {
			return bearer, "Authenticated User identities (including Ops/Admin) and Runner tokens may read and list Scripts. Service tokens are denied. Watch is not supported."
		}
		return bearer, "Ops/Admin only. Use UID and resourceVersion preconditions when deleting."
	}
	if resource == "runners" {
		if method == "post" {
			return bearer, "Runner tokens only. Register the Runner whose metadata.name matches the token subject. Ops/Admin and Service tokens cannot create Runners."
		}
		return bearer, "Ops/Admin manage Runners; Runner tokens can register/update their own Runner and heartbeat via /status. Runner cannot delete or list all Runners. Deletion requires Offline or Evicted state. Eviction and cancellation use ordinary Runner updates."
	}
	if read {
		description := "Anonymous and authenticated users may read."
		if part == "list" {
			description += " Public lists are limited to at most 100 items per page; continue until metadata.continue is empty."
		}
		if resource == "jobs" && part == "object" {
			description += " Runner tokens may GET only their assigned Jobs."
		}
		if resource == "jobs" && part == "list" {
			description += " Watch requires a Project owner/member user, including Ops/Admin without a cross-project override, returns newline-delimited WatchEvent JSON instead of JobList and cannot use field projection; restart List after 410."
		}
		return optionalBearer, description
	}
	if resource == "projects" {
		if method == "post" {
			return bearer, "Authenticated user creation; Gateway makes the caller an owner. Member labels ebs.io/member-user.<username> accept owner or builder. Each owner is charged one Project against their own quota. Project type uses metadata.labels[ebs.io/project-type] with personal or community values. Only Ops/Admin may select community Project type."
		}
		if part == "object" && (method == "put" || method == "patch") {
			return bearer, "Project owners may manage members and edit the Project. At least one active owner must remain; newly assigned owners are subject to quota. No cross-project override. Alternatively, a service token with this Project in MachineAccount.spec.projects and projects:update in spec.permissions. Both service grants are read on each request; missing grants return 403. Server metadata remains protected; service cannot change members or build-purpose."
		}
		return bearer, "Project owner with User, Ops or Admin scope only; no cross-project override."
	}
	if resource == "jobs" && part == "abort" {
		return bearer, "Project owner/member only, including Ops/Admin. Completed Jobs are returned unchanged. UID is required; optional reason is recorded."
	}
	if resource == "jobs" && part == "status" {
		return bearer, "Only the Runner assigned to this Job may PATCH status. Gateway verifies assignment and protected fields, then forwards the merged object to apiserver using PUT."
	}
	if method == "delete" {
		if resource == "builds" {
			return bearer, "Project owner only, including Ops/Admin acting as owner; no cross-project override."
		}
		return bearer, "Project owner or Admin; members cannot delete child resources."
	}
	if resource == "builds" && part == "list" && method == "post" {
		return bearer, "Project owner/member only for user tokens, including Ops/Admin without a cross-project override; or service token with this Project in MachineAccount.spec.projects and builds:create in spec.permissions. Grants are read on each request; missing grants return 403. Does not grant builds:abort. Build inputs remain subject to apiserver validation."
	}
	if resource == "builds" && part == "abort" {
		return bearer, "Project owner/member only for user tokens, including Ops/Admin without a cross-project override; or service token with this Project in MachineAccount.spec.projects and builds:abort in spec.permissions. Grants are read on each request; missing grants return 403. Independent of builds:create; the Build need not have been created by this account. Apiserver handles the existing abort protocol."
	}
	return bearer, "Project owner/member or Admin. Ops has ordinary project-member access, not a cross-project override."
}

func queryParameters(list, watch, fields bool) []object {
	parameters := []object{}
	query := func(name, typ, description string) {
		parameters = append(parameters, object{"name": name, "in": "query", "description": description, "schema": object{"type": typ}})
	}
	query("includeFields", "string", "Comma-separated JSON paths, e.g. metadata,status.phase. GET/List only, not watch. Type metadata is preserved.")
	query("excludeFields", "string", "Comma-separated paths excluded after includeFields, e.g. spec. Missing paths are ignored.")
	if list {
		query("limit", "integer", "Page size. Public resource lists cap at 100; Runner assignment lists accept 1–500.")
		query("continue", "string", "Opaque token from metadata.continue. Keep the other query parameters unchanged; empty means the last page.")
		query("labelSelector", "string", "Kubernetes label selector; supports equality, inequality, in, notin and existence.")
		if fields {
			query("fieldSelector", "string", "Supported indexed fields depend on the resource; =, ==, != (not in). Example: status.phase=Running for Jobs.")
		}
	}
	if watch {
		query("watch", "boolean", "Authenticated watch only. Response is a stream of WatchEvent JSON, not a list; no includeFields/excludeFields.")
		query("resourceVersion", "string", "Resume from a List or watch resourceVersion.")
		query("resourceVersionMatch", "string", "Exact or NotOlderThan.")
		query("allowWatchBookmarks", "boolean", "Allow BOOKMARK watch events.")
		query("timeoutSeconds", "integer", "Watch duration in seconds; Runner tokens accept 1–300.")
	}
	return parameters
}

func describeFieldSelector(op object, kind string) {
	parameters, _ := op["parameters"].([]object)
	for _, parameter := range parameters {
		if parameter["name"] != "fieldSelector" {
			continue
		}
		scheme := runtime.NewScheme()
		if err := ebsv1.AddToScheme(scheme); err != nil {
			fail(err)
		}
		fields := []string{}
		for _, field := range []string{"metadata.name", "metadata.namespace", "status.phase", "status.stage", "status.runner", "status.release.phase"} {
			if _, _, err := scheme.ConvertFieldLabel(ebsv1.SchemeGroupVersion.WithKind(kind), field, ""); err == nil {
				fields = append(fields, field)
			}
		}
		parameter["description"] = "Comma-separated =, == or != comparisons (not in). Supported fields: " + strings.Join(fields, ", ") + "."
	}
}

func add(paths object, path, method string, op object) {
	parameters, _ := op["parameters"].([]object)
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, "{") {
			parameters = append(parameters, object{"name": strings.Trim(segment, "{}"), "in": "path", "required": true, "schema": textSchema()})
		}
	}
	if len(parameters) > 0 {
		op["parameters"] = parameters
	}
	if paths[path] == nil {
		paths[path] = object{}
	}
	paths[path].(object)[method] = op
}
