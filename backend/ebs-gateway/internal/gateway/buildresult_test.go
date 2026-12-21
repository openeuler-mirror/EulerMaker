package gateway

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ebs-gateway/internal/identity"
)

const (
	buildPath      = "/apis/ebs/v1/projects/team/builds/item"
	resultPath     = "/apis/ebs/v1/projects/team/buildresults/item"
	publishedBuild = `{"kind":"Build","apiVersion":"ebs/v1","metadata":{"name":"item","namespace":"team","uid":"parent"},"status":{"phase":"Success","stage":"publish"}}`
	resultMeta     = `{"kind":"BuildResult","apiVersion":"ebs/v1","metadata":{"name":"item","namespace":"team","uid":"result","ownerReferences":[{"kind":"Build","apiVersion":"ebs/v1","name":"item","uid":"parent","controller":true}]}}`
)

func releaseResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestBuildResultRead(t *testing.T) {
	const query = "includeFields=status.specResults&excludeFields=metadata"
	const empty = `{"kind":"BuildResult","apiVersion":"ebs/v1","status":{"specResults":{}}}`
	large := strings.TrimSuffix(resultMeta, "}") + `,"status":{"specResults":{` + strings.Repeat(" ", 1<<20) + `"a/a.spec":"Succeeded","a/b.spec":"BuildFailed"}}}`
	id := strings.Repeat("a", 32)
	pat := "ebs_pat_v1.YWxpY2U." + id + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	var builds, checks, reads int
	api := newTestAPI(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("forwarded caller credentials")
		}
		switch r.URL.Path {
		case "/apis/iam.ebs/v1/users/alice":
			return releaseResponse(200, `{"metadata":{"name":"alice"},"spec":{"enabled":true,"scopes":["ebs:user"]}}`), nil
		case "/apis/iam.ebs/v1/machineaccounts/service":
			return releaseResponse(200, `{"metadata":{"name":"service"},"spec":{"type":"service","projects":["*"]}}`), nil
		case "/internal/iam/v1/users/authenticate":
			return releaseResponse(200, fmt.Sprintf(`{"authenticated":true,"username":"alice","uid":"user1","scopes":["ebs:user"],"credentialID":"%s","expiresAt":"2030-01-01T00:00:00Z"}`, id)), nil
		case buildPath:
			builds++
			if len(r.URL.Query()) != 1 || r.URL.Query().Get("includeFields") != "metadata,status.phase,status.stage" {
				t.Fatalf("unexpected Build lookup: %v", r.URL)
			}
			return releaseResponse(200, publishedBuild), nil
		case resultPath:
			if r.URL.RawQuery == "includeFields=metadata" {
				checks++
				return releaseResponse(200, resultMeta), nil
			}
			reads++
			if r.URL.RawQuery == query {
				return releaseResponse(200, empty), nil
			}
			if r.URL.RawQuery != "" {
				t.Fatalf("unexpected result query %s", r.URL)
			}
			return releaseResponse(200, large), nil
		default:
			t.Fatalf("unexpected lookup %s", r.URL)
		}
		return nil, nil
	}))
	router := api.Router()
	user, _ := api.tokens.Issue("alice", identity.UserType, identity.UserScope, time.Hour, api.now())
	runner, _ := api.tokens.Issue("runner", identity.RunnerType, "", time.Hour, api.now())
	service, _ := api.tokens.Issue("service", identity.ServiceType, "", time.Hour, api.now())
	for _, tc := range []struct {
		name, token, suffix string
		code                int
	}{
		{"anonymous", "", "", 200}, {"user", user, "?" + query, 200}, {"PAT", pat, "?" + query, 200},
		{"invalid", "invalid", "", 401}, {"runner", runner, "", 403}, {"service", service, "", 403},
		{"watch", "", "?watch=1", 403}, {"repeated watch", user, "?watch=false&watch=true", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builds, checks, reads = 0, 0, 0
			r := httptest.NewRequest(http.MethodGet, resultPath+tc.suffix, nil)
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("got %d, want %d", w.Code, tc.code)
			}
			if tc.code != 200 {
				if builds+reads+checks != 0 {
					t.Fatal("denied request reached EBS resources")
				}
				return
			}
			want := large
			if tc.suffix != "" {
				want = empty
			}
			if builds != 2 || checks != 1 || reads != 1 || w.Body.String() != want {
				t.Fatalf("builds=%d checks=%d reads=%d received %d bytes", builds, checks, reads, w.Body.Len())
			}
		})
	}
	for _, route := range router.Routes() {
		if strings.Contains(route.Path, "buildresults") && (route.Method != "GET" || route.Path != "/apis/ebs/v1/projects/:project/buildresults/:name") {
			t.Fatalf("unexpected route %+v", route)
		}
	}
}

func TestBuildResultVisibility(t *testing.T) {
	deleting := func(body string) string {
		return strings.Replace(body, `"metadata":{`, `"metadata":{"deletionTimestamp":"2026-01-01T00:00:00Z",`, 1)
	}
	for _, tc := range []struct {
		name           string
		step, upstream int
		body           string
		want           int
	}{
		{"missing build", 1, 404, "", 404},
		{"uncommitted", 1, 200, strings.Replace(publishedBuild, "Success", "Processing", 1), 404},
		{"aborted", 1, 200, strings.Replace(publishedBuild, "Success", "Aborted", 1), 404},
		{"unpublished", 1, 200, strings.Replace(publishedBuild, "publish", "build", 1), 404},
		{"deleting build", 1, 200, deleting(publishedBuild), 404},
		{"wrong project", 1, 200, strings.Replace(publishedBuild, "team", "other", 1), 502},
		{"no UID", 1, 200, strings.Replace(publishedBuild, "parent", "", 1), 502},
		{"unavailable build", 1, 503, "", 503},
		{"missing result", 2, 404, "", 404},
		{"unavailable index", 2, 503, "", 503},
		{"malformed result", 2, 200, "{", 502},
		{"wrong result", 2, 200, strings.Replace(resultMeta, "item", "other", 1), 502},
		{"wrong owner UID", 2, 200, strings.Replace(resultMeta, "parent", "other", 1), 502},
		{"wrong owner kind", 2, 200, strings.Replace(resultMeta, `"Build"`, `"Job"`, 1), 502},
		{"not controller", 2, 200, strings.Replace(resultMeta, "true", "false", 1), 502},
		{"deleting result", 2, 200, deleting(resultMeta), 404},
		{"deletion started", 4, 200, deleting(publishedBuild), 404},
		{"build gone", 4, 404, "", 404},
		{"build replaced", 4, 200, strings.Replace(publishedBuild, "parent", "replacement", 1), 404},
		{"recheck timeout", 4, 0, "", 503},
		{"result gone", 3, 404, "", 404},
		{"read failed", 3, 503, "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := 0
			api := newTestAPI(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				step++
				if step > tc.step {
					t.Fatalf("continued after denial: %v", r.URL)
				}
				if (step == 1 || step == 4) != (r.URL.Path == buildPath) {
					t.Fatalf("unexpected request at step %d: %s", step, r.URL)
				}
				if step == tc.step {
					if tc.upstream == 0 {
						return nil, context.DeadlineExceeded
					}
					return releaseResponse(tc.upstream, tc.body), nil
				}
				if r.URL.Path == buildPath {
					return releaseResponse(200, publishedBuild), nil
				}
				resp := releaseResponse(200, resultMeta)
				resp.Header.Set("X-Result", "private-until-checked")
				return resp, nil
			}))
			w := httptest.NewRecorder()
			api.Router().ServeHTTP(w, httptest.NewRequest("GET", resultPath+"?excludeFields=metadata", nil))
			if step != tc.step || w.Code != tc.want || w.Header().Get("X-Result") != "" || strings.Contains(w.Body.String(), "ownerReferences") {
				t.Fatalf("step=%d status=%d response=%s", step, w.Code, w.Body.String())
			}
		})
	}
}
