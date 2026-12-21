package openapi

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
)

func TestUserQuotaContract(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	userSpec := schemas["ebs-api.iam.v1.UserSpec"].(map[string]any)["properties"].(map[string]any)
	if userSpec["quota"].(map[string]any)["$ref"] != "#/components/schemas/ebs-api.iam.v1.UserQuota" {
		t.Fatal("UserSpec quota schema is missing")
	}
	quota := schemas["ebs-api.iam.v1.UserQuota"].(map[string]any)["properties"].(map[string]any)
	projects := quota["projects"].(map[string]any)
	if projects["type"] != "integer" || projects["format"] != "int32" || projects["minimum"] != float64(0) {
		t.Fatalf("unexpected project quota schema: %v", projects)
	}
	if _, exists := projects["default"]; exists {
		t.Fatal("missing quota must not default to 20")
	}
	paths := doc["paths"].(map[string]any)
	for _, method := range []string{"put", "patch"} {
		op := paths["/apis/iam.ebs/v1/users/{name}"].(map[string]any)[method].(map[string]any)
		description := op["description"].(string)
		for _, required := range []string{"Admin login JWT", "only spec.quota", "all other fields must remain unchanged", "PATs are forbidden"} {
			if !strings.Contains(description, required) {
				t.Fatalf("%s User description missing %q", method, required)
			}
		}
	}
}

func TestDocumentContract(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["openapi"] != "3.0.3" {
		t.Fatalf("version=%v", doc["openapi"])
	}
	servers := doc["servers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["url"] != "/" {
		t.Fatalf("servers=%v", servers)
	}
	var checkRefs func(any)
	checkRefs = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if ref, ok := value["$ref"].(string); ok {
				if !strings.HasPrefix(ref, "#/components/") {
					t.Fatalf("nonlocal ref=%s", ref)
				}
				var target any = doc
				for _, segment := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
					mapping, ok := target.(map[string]any)
					if !ok {
						t.Fatalf("invalid ref=%s", ref)
					}
					target, ok = mapping[segment]
					if !ok {
						t.Fatalf("unresolved ref=%s", ref)
					}
				}
			}
			for _, child := range value {
				checkRefs(child)
			}
		case []any:
			for _, child := range value {
				checkRefs(child)
			}
		}
	}
	checkRefs(doc)
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	if _, exists := schemas["JobUpdate"]; exists {
		t.Fatal("Job ordinary update schema is no longer exposed")
	}
	paths := doc["paths"].(map[string]any)
	if _, exists := schemas["JobCreate"]; exists {
		t.Fatal("Job create schema is still exposed")
	}
	if _, exists := paths["/apis/ebs/v1/projects/{project}/jobs"].(map[string]any)["post"]; exists {
		t.Fatal("Job creation is still exposed")
	}
	if _, exists := paths["/apis/ebs/v1/projects/{project}/status"]; exists {
		t.Fatal("Project status subresource is still exposed")
	}
	if _, exists := schemas["ProjectStatusUpdate"]; exists {
		t.Fatal("Project status update schema is still exposed")
	}
	jobPath := "/apis/ebs/v1/projects/{project}/jobs/{name}"
	if _, exists := paths[jobPath].(map[string]any)["delete"]; exists {
		t.Fatal("Job deletion is still exposed")
	}
	for _, method := range []string{"put", "patch"} {
		if _, exists := paths[jobPath].(map[string]any)[method]; exists {
			t.Fatalf("Job ordinary %s is still exposed", method)
		}
		if _, exists := paths[jobPath+"/status"].(map[string]any)[method]; exists != (method == "patch") {
			t.Fatalf("Job status %s exposed=%v, want %v", method, exists, method == "patch")
		}
	}
	if _, exists := paths[jobPath+"/abort"].(map[string]any)["post"]; !exists {
		t.Fatal("Job abort is missing")
	}
	for _, name := range []string{"MachineRequest", "ebs-api.iam.v1.MachineAccountSpec"} {
		properties := schemas[name].(map[string]any)["properties"].(map[string]any)
		typ := properties["type"].(map[string]any)
		if !reflect.DeepEqual(typ["enum"], []any{"runner", "service"}) {
			t.Fatalf("%s type enum=%v", name, typ["enum"])
		}
		if name == "MachineRequest" && typ["default"] != "runner" {
			t.Fatalf("registration default type=%v", typ["default"])
		}
		projects := properties["projects"].(map[string]any)
		permissions := properties["permissions"].(map[string]any)
		if projects["type"] != "array" || projects["items"].(map[string]any)["type"] != "string" || permissions["type"] != "array" {
			t.Fatalf("%s grants schemas: projects=%v permissions=%v", name, projects, permissions)
		}
		enum := permissions["items"].(map[string]any)["enum"].([]any)
		sort.Slice(enum, func(i, j int) bool { return enum[i].(string) < enum[j].(string) })
		if !reflect.DeepEqual(enum, []any{"builds:abort", "builds:create", "projects:update"}) {
			t.Fatalf("%s permission enum=%v", name, enum)
		}
	}
	buildStatus := schemas["ebs-api.ebs.v1.BuildStatus"].(map[string]any)["properties"].(map[string]any)
	phases := buildStatus["phase"].(map[string]any)["enum"].([]any)
	wantPhases := ebsv1.BuildPhaseValues()
	if len(phases) != len(wantPhases) {
		t.Fatalf("Build phase enum=%v, want %v", phases, wantPhases)
	}
	for i, phase := range phases {
		if phase != wantPhases[i] {
			t.Fatalf("Build phase enum=%v, want %v", phases, wantPhases)
		}
	}
	ids := map[string]bool{}
	for path, value := range doc["paths"].(map[string]any) {
		if !strings.HasPrefix(path, "/auth/") && !strings.HasPrefix(path, "/apis/") {
			t.Fatalf("unexpected path=%s", path)
		}
		for method, operation := range value.(map[string]any) {
			op := operation.(map[string]any)
			id, _ := op["operationId"].(string)
			if id == "" || ids[id] {
				t.Fatalf("duplicate or empty operationId=%q", id)
			}
			ids[id] = true
			if len(op["responses"].(map[string]any)) == 0 || op["description"] == "" {
				t.Fatalf("incomplete %s %s", method, path)
			}
			if _, ok := op["security"].([]any); !ok {
				t.Fatalf("missing security for %s %s", method, path)
			}
			parameters, _ := op["parameters"].([]any)
			pathParameters := map[string]bool{}
			for _, value := range parameters {
				param := value.(map[string]any)
				if param["in"] == "path" && param["required"] == true {
					pathParameters[param["name"].(string)] = true
				}
			}
			for _, segment := range strings.Split(path, "/") {
				if strings.HasPrefix(segment, "{") && !pathParameters[strings.Trim(segment, "{} ")] {
					t.Fatalf("missing parameter in %s", path)
				}
			}
		}
	}
}

func TestPersonalCredentialContract(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	components := doc["components"].(map[string]any)
	bearer := components["securitySchemes"].(map[string]any)["BearerAuth"].(map[string]any)
	if bearer["bearerFormat"] != "JWT or PAT" {
		t.Fatal("Bearer contract omits PAT")
	}
	schemas := components["schemas"].(map[string]any)
	request := schemas["PersonalCredentialRequest"].(map[string]any)
	days := request["properties"].(map[string]any)["expiresInDays"].(map[string]any)
	if request["additionalProperties"] != false || days["default"] != float64(365) || days["minimum"] != float64(1) || days["maximum"] != float64(730) {
		t.Fatal("invalid credential input constraints")
	}
	properties := schemas["PersonalCredential"].(map[string]any)["properties"].(map[string]any)
	if properties["token"] != nil || properties["secretHash"] != nil {
		t.Fatal("credential metadata exposes secrets")
	}
	paths := doc["paths"].(map[string]any)
	for _, tc := range []struct{ path, method, phrase string }{
		{"/auth/credentials", "post", "login JWT"},
		{"/auth/credentials", "get", "caller"},
		{"/auth/credentials/{id}", "delete", "self-revocation"},
		{"/auth/check", "post", "PAT"},
		{"/auth/users/{name}/password", "put", "not a PAT"},
		{"/apis/iam.ebs/v1/users/{name}", "patch", "PATs are forbidden"},
		{"/apis/iam.ebs/v1/users/{name}", "put", "PATs are forbidden"},
	} {
		op := paths[tc.path].(map[string]any)[tc.method].(map[string]any)
		if !strings.Contains(op["description"].(string), tc.phrase) || len(op["security"].([]any)) == 0 {
			t.Fatalf("missing permission contract for %s %s", tc.method, tc.path)
		}
	}
	deleteResponse := paths["/auth/credentials/{id}"].(map[string]any)["delete"].(map[string]any)["responses"].(map[string]any)["204"].(map[string]any)
	if deleteResponse["content"] != nil {
		t.Fatal("204 response must not define a body")
	}
}

func TestTransformedResponseSchemas(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	for name, fields := range map[string][]string{
		"ServiceEndpoints":     {"artifactManagers", "gitServer"},
		"LoginResponse":        {"token", "tokenType", "expiresIn"},
		"MachineTokenResponse": {"accessToken", "tokenType", "expiresIn"},
		"CheckResponse":        {"authenticated", "identity", "expiresAt"},
	} {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(doc.Components.Schemas[name], &schema); err != nil {
			t.Fatal(err)
		}
		if len(schema.Properties) != len(fields) {
			t.Fatalf("%s fields=%v", name, schema.Properties)
		}
		for _, field := range fields {
			if schema.Properties[field] == nil {
				t.Fatalf("%s missing %s", name, field)
			}
		}
	}
}

func TestMachineTokenSchemas(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				OneOf []struct {
					Type                 string
					AdditionalProperties bool
					Required             []string
					MaxProperties        *int
					Properties           map[string]json.RawMessage
				}
				Properties map[string]json.RawMessage
			}
		}
	}
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	variants := doc.Components.Schemas["MachineTokenRequest"].OneOf
	if len(variants) != 2 {
		t.Fatalf("machine token variants=%+v", variants)
	}
	runner, service := variants[0], variants[1]
	if runner.Type != "object" || runner.AdditionalProperties || len(runner.Required) != 1 || runner.Required[0] != "runner" || len(runner.Properties) != 1 {
		t.Fatalf("runner request=%+v", runner)
	}
	if service.Type != "object" || service.AdditionalProperties || service.MaxProperties == nil || *service.MaxProperties != 0 {
		t.Fatalf("service request=%+v", service)
	}
	var identity struct {
		Properties map[string]struct{ Enum []string }
	}
	if err := json.Unmarshal(doc.Components.Schemas["CheckResponse"].Properties["identity"], &identity); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(identity.Properties["type"].Enum, ","); got != "user,runner,service" {
		t.Fatalf("identity types=%s", got)
	}
}

func TestProjectDeleteNotExposed(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	path := doc.Paths["/apis/ebs/v1/projects/{project}"]
	if _, ok := path["delete"]; ok {
		t.Fatal("Project DELETE is exposed")
	}
	for _, method := range []string{"get", "put", "patch"} {
		if _, ok := path[method]; !ok {
			t.Fatalf("Project %s missing", method)
		}
	}
}

func TestBuildResultContract(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	const base = "/apis/ebs/v1/projects/{project}/buildresults"
	for path := range paths {
		if strings.Contains(path, "buildresults") && path != base+"/{name}" {
			t.Fatalf("unexpected BuildResult operation %s", path)
		}
	}
	methods := paths[base+"/{name}"].(map[string]any)
	op := methods["get"].(map[string]any)
	security := op["security"].([]any)
	if len(methods) != 1 || len(security) != 2 || len(security[0].(map[string]any)) != 0 || security[1].(map[string]any)["BearerAuth"] == nil {
		t.Fatalf("expected public, GET-only BuildResult with optional Bearer authentication")
	}
	success := op["responses"].(map[string]any)["200"].(map[string]any)
	jsonType := success["content"].(map[string]any)["application/json"].(map[string]any)
	if jsonType["schema"].(map[string]any)["$ref"] != "#/components/schemas/ebs-api.ebs.v1.BuildResult" {
		t.Fatal("unexpected BuildResult response schema")
	}
}
