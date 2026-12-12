package policy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"ebs-gateway/internal/identity"
	"ebs-gateway/internal/mutation"
)

func TestRunnerJobStatusUpdateWhitelist(t *testing.T) {
	who := identity.Principal{Type: identity.RunnerType, Subject: "runner-1"}
	route := Route{Resource: "jobs", Project: "team", Name: "job-1", Subresource: "status", Method: http.MethodPatch}
	old := mutation.Object{
		"apiVersion": "ebs/v1", "kind": "Job",
		"metadata": map[string]any{"name": "job-1", "namespace": "team", "resourceVersion": "1"},
		"spec":     map[string]any{"command": "build"},
		"status":   map[string]any{"runner": "runner-1", "phase": "Running"},
	}
	allowed := mutation.Object{
		"apiVersion": "ebs/v1", "kind": "Job",
		"metadata": map[string]any{"name": "job-1", "namespace": "team", "resourceVersion": "1"},
		"spec":     map[string]any{"command": "build"},
		"status":   map[string]any{"runner": "runner-1", "phase": "Succeeded"},
	}
	if err := (&Authorizer{}).ValidateUpdate(context.Background(), who, route, old, allowed); err != nil {
		t.Fatalf("allowed phase update was rejected: %v", err)
	}
	postRun := mutation.Object{
		"apiVersion": "ebs/v1", "kind": "Job",
		"metadata": map[string]any{"name": "job-1", "namespace": "team", "resourceVersion": "1"},
		"spec":     map[string]any{"command": "build"},
		"status": map[string]any{
			"runner": "runner-1", "phase": "Running", "stage": "PostRun",
			"result": map[string]any{"status": "InstallFailed", "missingDeps": map[string]any{"missing": map[string]any{}}},
		},
	}
	if err := (&Authorizer{}).ValidateUpdate(context.Background(), who, route, old, postRun); err != nil {
		t.Fatalf("first build/install result write was rejected: %v", err)
	}
	updatedResult := mutation.Object{
		"apiVersion": "ebs/v1", "kind": "Job",
		"metadata": map[string]any{"name": "job-1", "namespace": "team", "resourceVersion": "1"},
		"spec":     map[string]any{"command": "build"},
		"status": map[string]any{
			"runner": "runner-1", "phase": "Succeeded", "stage": "PostRun",
			"result": map[string]any{"status": "Succeeded"},
		},
	}
	if err := (&Authorizer{}).ValidateUpdate(context.Background(), who, route, postRun, updatedResult); err != nil {
		t.Fatalf("subsequent install result update was rejected: %v", err)
	}
	for _, test := range []struct {
		name   string
		status map[string]any
	}{
		{"runner reassignment", map[string]any{"runner": "runner-2", "phase": "Succeeded"}},
		{"new protected field", map[string]any{"runner": "runner-1", "phase": "Succeeded", "secret": "x"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := mutation.Object{
				"apiVersion": "ebs/v1", "kind": "Job",
				"metadata": map[string]any{"name": "job-1", "namespace": "team", "resourceVersion": "1"},
				"spec":     map[string]any{"command": "build"},
				"status":   test.status,
			}
			if err := (&Authorizer{}).ValidateUpdate(context.Background(), who, route, old, candidate); err == nil {
				t.Fatal("protected Job status change was allowed")
			}
		})
	}
}

func TestRunnerJobMemoryUsageUpdate(t *testing.T) {
	route := Route{Resource: "jobs", Project: "team", Name: "job-1", Subresource: "status", Method: http.MethodPatch}
	for _, phase := range []string{"Running", "Succeeded", "Failed"} {
		for _, subject := range []string{"runner-1", "runner-2"} {
			t.Run(phase+"/"+subject, func(t *testing.T) {
				old := mutation.Object{
					"metadata": map[string]any{"name": "job-1", "namespace": "team", "resourceVersion": "1"},
					"status":   map[string]any{"runner": "runner-1", "phase": "Running", "stage": "PostRun"},
				}
				candidate := mutation.Object{"metadata": old["metadata"], "status": map[string]any{
					"runner": "runner-1", "phase": phase, "stage": "PostRun",
					"resourceUsage": map[string]any{"memory": map[string]any{
						"peakBytes": float64(1024), "peakSource": "sampled", "collectionStatus": "partial",
					}},
				}}
				who := identity.Principal{Type: identity.RunnerType, Subject: subject}
				err := (&Authorizer{}).ValidateUpdate(context.Background(), who, route, old, candidate)
				if subject == "runner-1" {
					if err != nil {
						t.Fatalf("assigned runner memory report rejected: %v", err)
					}
				} else if denied, ok := err.(*Error); !ok || denied.Status != http.StatusForbidden {
					t.Fatalf("foreign runner report: error=%v, want forbidden", err)
				}
			})
		}
	}
}

func TestUpdateVersionAndStatusBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, resource, subresource string
		change                      func(mutation.Object)
		want                        int
	}{
		{"runner ordinary version", "runners", "", func(o mutation.Object) { objectMap(o["metadata"])["resourceVersion"] = "2" }, 0},
		{"job status version", "jobs", "status", func(o mutation.Object) { objectMap(o["metadata"])["resourceVersion"] = "2" }, http.StatusForbidden},
		{"status spec protection", "jobs", "status", func(o mutation.Object) { o["spec"] = map[string]any{"type": "vm"} }, http.StatusForbidden},
		{"status metadata protection", "jobs", "status", func(o mutation.Object) { objectMap(o["metadata"])["labels"] = map[string]any{"pool": "new"} }, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := mutation.Object{
				"metadata": map[string]any{"name": "worker", "uid": "id", "resourceVersion": "1"},
				"spec":     map[string]any{"type": "ct"},
				"status":   map[string]any{"phase": "Online"},
			}
			raw, _ := json.Marshal(old)
			candidate, err := mutation.ParseObject(raw)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(candidate)
			who := identity.Principal{Type: identity.RunnerType, Subject: "worker"}
			route := Route{Resource: tc.resource, Name: "worker", Subresource: tc.subresource, Method: http.MethodPatch}
			err = (&Authorizer{}).ValidateUpdate(context.Background(), who, route, old, candidate)
			if tc.want == 0 {
				if err != nil {
					t.Fatal(err)
				}
			} else if denied, ok := err.(*Error); !ok || denied.Status != tc.want {
				t.Fatalf("error=%v, want status=%d", err, tc.want)
			}
		})
	}
}

func TestUserQuotaUpdateBoundaries(t *testing.T) {
	for _, scope := range []string{"ebs:user", "ebs:admin"} {
		for _, tc := range []struct {
			name, contentType, patch string
			ordinaryOnly, denied     bool
			missingQuota             bool
		}{
			{name: "set quota", patch: `{"spec":{"quota":{"projects":30}}}`},
			{name: "add missing quota", patch: `{"spec":{"quota":{"projects":30}}}`, missingQuota: true},
			{name: "zero quota", patch: `{"spec":{"quota":{"projects":0}}}`},
			{name: "remove quota", patch: `{"spec":{"quota":null}}`},
			{name: "remove projects", patch: `{"spec":{"quota":{"projects":null}}}`},
			{name: "numeric validation belongs to apiserver", patch: `{"spec":{"quota":{"projects":-1}}}`},
			{name: "quota and profile", patch: `{"spec":{"quota":{"projects":30},"displayName":"changed"}}`, ordinaryOnly: true},
			{name: "quota and disabling", patch: `{"spec":{"quota":{"projects":30},"enabled":false}}`, ordinaryOnly: true},
			{name: "quota and role", patch: `{"spec":{"quota":{"projects":30},"scopes":["ebs:ops"]}}`, ordinaryOnly: true},
			{name: "quota and labels", patch: `{"spec":{"quota":{"projects":30}},"metadata":{"labels":{"extra":"value"}}}`, ordinaryOnly: true},
			{name: "quota and annotations", patch: `{"spec":{"quota":{"projects":30}},"metadata":{"annotations":{"extra":"value"}}}`, ordinaryOnly: true},
			{name: "replace spec", patch: `{"spec":null}`, ordinaryOnly: true},
			{name: "protected credential", patch: `{"spec":{"quota":{"projects":30},"credential":"value"}}`, denied: true},
			{name: "JSON patch quota", contentType: "application/json-patch+json", patch: `[{"op":"replace","path":"/spec/quota/projects","value":30}]`},
			{name: "JSON patch copy quota to profile", contentType: "application/json-patch+json", patch: `[{"op":"copy","from":"/spec/quota/projects","path":"/spec/displayName"}]`, ordinaryOnly: true},
			{name: "JSON patch move enabled", contentType: "application/json-patch+json", patch: `[{"op":"move","from":"/spec/enabled","path":"/spec/quota/projects"}]`, ordinaryOnly: true},
			{name: "replace metadata", patch: `{"metadata":{"name":"target","resourceVersion":"2"}}`, denied: true},
		} {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				old := []byte(`{"apiVersion":"iam.ebs/v1","kind":"User","metadata":{"name":"target","resourceVersion":"1"},"spec":{"enabled":true,"scopes":["` + scope + `"],"displayName":"original","quota":{"projects":20}}}`)
				if tc.missingQuota {
					old = []byte(strings.Replace(string(old), `,"quota":{"projects":20}`, "", 1))
				}
				contentType := tc.contentType
				if contentType == "" {
					contentType = "application/merge-patch+json"
				}
				_, previous, candidate, err := mutation.Prepare(old, []byte(tc.patch), http.MethodPatch, contentType, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				who := identity.Principal{Type: identity.UserType, Subject: "operator", Scope: identity.AdminScope}
				route := Route{Resource: "users", Name: "target", Method: http.MethodPatch}
				err = (&Authorizer{}).ValidateUpdate(context.Background(), who, route, previous, candidate)
				wantDenied := tc.denied || (tc.ordinaryOnly && scope == "ebs:admin")
				if (err != nil) != wantDenied {
					t.Fatalf("ValidateUpdate error=%v, want denied=%v", err, wantDenied)
				}
			})
		}
	}
}
