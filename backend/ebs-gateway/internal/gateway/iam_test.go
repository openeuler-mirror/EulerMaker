package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"ebs-gateway/internal/identity"
	"ebs-gateway/internal/upstream"
)

func TestUserUpdateChain(t *testing.T) {
	const path = "/apis/iam.ebs/v1/users/alice"
	const old = `{"apiVersion":"iam.ebs/v1","kind":"User","metadata":{"name":"alice","resourceVersion":"7"},"spec":{"enabled":true,"scopes":["ebs:user"],"displayName":"original"}}`
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		for _, tc := range []struct {
			name, scopes string
			status       int
		}{
			{"ordinary update", "ebs:user", http.StatusOK},
			{"admin promotion", "ebs:admin", http.StatusForbidden},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				reads, writes := 0, 0
				api := newTestAPI(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body := old
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/apis/iam.ebs/v1/users/operator":
						body = `{"metadata":{"name":"operator"},"spec":{"enabled":true,"scopes":["ebs:admin"]}}`
					case r.Method == http.MethodGet && r.URL.Path == path:
						reads++
					case r.Method == http.MethodPut && r.URL.Path == path:
						writes++
						var object struct {
							Metadata struct{ ResourceVersion string }
							Spec     struct{ DisplayName string }
						}
						if err := json.NewDecoder(r.Body).Decode(&object); err != nil {
							t.Fatal(err)
						}
						if object.Metadata.ResourceVersion != "7" || object.Spec.DisplayName != "updated" {
							t.Fatalf("invalid update: %+v", object)
						}
					default:
						t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}))
				token, err := api.tokens.Issue("operator", identity.UserType, identity.AdminScope, time.Hour, api.now())
				if err != nil {
					t.Fatal(err)
				}
				body := strings.Replace(strings.Replace(old, "original", "updated", 1), "ebs:user", tc.scopes, 1)
				contentType := "application/json"
				if method == http.MethodPatch {
					body = `{"spec":{"displayName":"updated","scopes":["` + tc.scopes + `"]}}`
					contentType = "application/merge-patch+json"
				}
				request := httptest.NewRequest(method, path, strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("Content-Type", contentType)
				response := httptest.NewRecorder()
				api.Router().ServeHTTP(response, request)
				wantWrites := 0
				if tc.status == http.StatusOK {
					wantWrites = 1
				}
				if response.Code != tc.status || reads != 1 || writes != wantWrites {
					t.Fatalf("status=%d reads=%d writes=%d body=%s", response.Code, reads, writes, response.Body)
				}
			})
		}
	}
}

func TestMachineAccountDirectForwarding(t *testing.T) {
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/apis/iam.ebs/v1/machineaccounts?limit=20"},
		{http.MethodGet, "/apis/iam.ebs/v1/machineaccounts/automation"},
		{http.MethodDelete, "/apis/iam.ebs/v1/machineaccounts/automation"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			calls := 0
			api := newTestAPI(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
				body := `{"ok":true}`
				if request.URL.Path == "/apis/iam.ebs/v1/users/admin" {
					body = `{"metadata":{"name":"admin"},"spec":{"enabled":true,"scopes":["ebs:admin"]}}`
				} else {
					calls++
					if request.Method != tc.method || request.URL.RequestURI() != tc.path {
						t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			token, err := api.tokens.Issue("admin", identity.UserType, identity.AdminScope, time.Hour, api.now())
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(tc.method, tc.path, nil)
			request.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			api.Router().ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Body.String() != `{"ok":true}` || calls != 1 {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, calls, response.Body)
			}
		})
	}
}

func TestUserDeleteProtection(t *testing.T) {
	const ordinary = `{"spec":{"scopes":["ebs:user"]}}`
	for _, tc := range []struct {
		name, object string
		status       int
	}{
		{"ordinary", ordinary, http.StatusOK},
		{"admin", `{"spec":{"scopes":["ebs:admin"]}}`, http.StatusForbidden},
		{"oversized", ordinary + strings.Repeat(" ", 64), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			client, err := upstream.New("http://iam", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls = append(calls, r.Method)
				if r.Method == http.MethodGet && r.URL.Query().Get("includeFields") != "spec.scopes" {
					t.Fatalf("unexpected delete protection lookup: %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.object))}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			api := &Handler{upstream: client, bodyLimit: 64}
			router := gin.New()
			router.DELETE("/users/:name", api.protectAdminUser, api.upstream.Forward)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/users/example", nil))
			wantCalls := "GET"
			if tc.status == http.StatusOK {
				wantCalls = "GET,DELETE"
			}
			if response.Code != tc.status || strings.Join(calls, ",") != wantCalls {
				t.Fatalf("status=%d upstream=%v; want status=%d upstream=%s", response.Code, calls, tc.status, wantCalls)
			}
		})
	}
}

func TestUserQuotaUpdateChain(t *testing.T) {
	const path = "/apis/iam.ebs/v1/users/target"
	for _, targetScope := range []string{"ebs:user", "ebs:admin"} {
		for _, contentType := range []string{"application/json", "application/merge-patch+json", "application/json-patch+json"} {
			for _, upstreamStatus := range []int{200, 409, 422} {
				t.Run(fmt.Sprintf("%s/%s/%d", targetScope, contentType, upstreamStatus), func(t *testing.T) {
					old := `{"apiVersion":"iam.ebs/v1","kind":"User","metadata":{"name":"target","uid":"uid","resourceVersion":"7"},"spec":{"enabled":true,"scopes":["` + targetScope + `"],"quota":{"projects":20}}}`
					reads, writes := 0, 0
					api := newTestAPI(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
						status, body := 200, old
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/apis/iam.ebs/v1/users/operator":
							body = `{"metadata":{"name":"operator"},"spec":{"enabled":true,"scopes":["ebs:admin"]}}`
						case r.Method == http.MethodGet && r.URL.Path == path:
							reads++
						case r.Method == http.MethodPut && r.URL.Path == path:
							writes++
							var candidate struct {
								Metadata struct{ UID, ResourceVersion string }
								Spec     struct {
									Scopes []string
									Quota  struct{ Projects int }
								}
							}
							if err := json.NewDecoder(r.Body).Decode(&candidate); err != nil {
								t.Fatal(err)
							}
							if candidate.Metadata.UID != "uid" || candidate.Metadata.ResourceVersion != "7" ||
								candidate.Spec.Quota.Projects != 30 || len(candidate.Spec.Scopes) != 1 || candidate.Spec.Scopes[0] != targetScope {
								t.Fatalf("incorrect candidate: %+v", candidate)
							}
							status, body = upstreamStatus, `{"kind":"Status","message":"upstream result"}`
						default:
							t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
						}
						return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
					}))
					token, err := api.tokens.Issue("operator", identity.UserType, identity.AdminScope, time.Hour, api.now())
					if err != nil {
						t.Fatal(err)
					}
					method, body := http.MethodPatch, `{"spec":{"quota":{"projects":30}}}`
					switch contentType {
					case "application/json":
						method, body = http.MethodPut, strings.Replace(old, `"projects":20`, `"projects":30`, 1)
					case "application/json-patch+json":
						body = `[{"op":"test","path":"/metadata/resourceVersion","value":"7"},{"op":"replace","path":"/spec/quota/projects","value":30}]`
					}
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("Content-Type", contentType)
					rec := httptest.NewRecorder()
					api.Router().ServeHTTP(rec, req)
					if rec.Code != upstreamStatus || reads != 1 || writes != 1 || !strings.Contains(rec.Body.String(), "upstream result") {
						t.Fatalf("status=%d reads=%d writes=%d body=%s", rec.Code, reads, writes, rec.Body)
					}
				})
			}
		}
	}
}

func TestUserQuotaUpdateRequiresAdmin(t *testing.T) {
	for _, who := range []identity.Principal{
		{},
		{Type: identity.UserType, Scope: identity.UserScope},
		{Type: identity.UserType, Scope: identity.OpsScope},
		{Type: identity.RunnerType},
		{Type: identity.ServiceType},
	} {
		for _, method := range []string{http.MethodPut, http.MethodPatch} {
			t.Run(string(who.Type)+"/"+string(who.Scope)+"/"+method, func(t *testing.T) {
				api := newTestAPI(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body := ""
					switch r.URL.Path {
					case "/apis/iam.ebs/v1/users/operator":
						body = `{"metadata":{"name":"operator"},"spec":{"enabled":true,"scopes":["` + string(who.Scope) + `"]}}`
					case "/apis/iam.ebs/v1/machineaccounts/operator":
						body = `{"metadata":{"name":"operator"},"spec":{"type":"service","projects":["*"],"permissions":["projects:update"]}}`
					default:
						t.Fatalf("denied caller accessed User: %s %s", r.Method, r.URL)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
				}))
				req := httptest.NewRequest(method, "/apis/iam.ebs/v1/users/target", strings.NewReader(`{"spec":{"quota":{"projects":30}}}`))
				req.Header.Set("Content-Type", "application/merge-patch+json")
				want := http.StatusUnauthorized
				if who.Type != "" {
					token, err := api.tokens.Issue("operator", who.Type, who.Scope, time.Hour, api.now())
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Authorization", "Bearer "+token)
					want = http.StatusForbidden
				}
				rec := httptest.NewRecorder()
				api.Router().ServeHTTP(rec, req)
				if rec.Code != want {
					t.Fatalf("status=%d want=%d body=%s", rec.Code, want, rec.Body)
				}
			})
		}
	}
}
