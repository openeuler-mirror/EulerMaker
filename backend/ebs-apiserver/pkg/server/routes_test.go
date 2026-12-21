package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints"
	"k8s.io/apiserver/pkg/endpoints/filters"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/storage"

	ebsv1 "ebs-api/ebs/v1"
	jobstore "ebs-apiserver/pkg/registry/ebs/job"
	esclient "ebs-apiserver/pkg/storage/es"
)

func testResourceRoutes(t *testing.T, client *esclient.Client) (*restful.Container, *jobstore.Lifecycle) {
	t.Helper()
	info, _, err := CreateAPIGroupInfo(testRESTOptions(), client)
	if err != nil {
		t.Fatal(err)
	}
	storage := info.VersionedResourcesStorageMap["v1"]
	container := restful.NewContainer()
	group := &endpoints.APIGroupVersion{
		Storage: map[string]rest.Storage{
			"buildresults": storage["buildresults"],
			"oldjobs":      storage["oldjobs"], "jobs": storage["jobs"], "jobs/archive": storage["jobs/archive"],
			"jobs/finalizers": storage["jobs/finalizers"], "oldjobs/finalizers": storage["oldjobs/finalizers"],
		},
		Root: "/apis", GroupVersion: ebsv1.SchemeGroupVersion, OptionsExternalVersion: &schema.GroupVersion{Version: "v1"},
		Creater: Scheme, Convertor: Scheme, UnsafeConvertor: runtime.UnsafeObjectConvertor(Scheme),
		Defaulter: Scheme, Typer: Scheme, Namer: meta.NewAccessor(),
		TypeConverter:              managedfields.NewDeducedTypeConverter(),
		EquivalentResourceRegistry: runtime.NewEquivalentResourceRegistry(),
		ParameterCodec:             metav1.ParameterCodec, Serializer: Codecs,
		MaxRequestBodyBytes: maxRequestBodyBytes,
	}
	if _, _, err := group.InstallREST(container); err != nil {
		t.Fatal(err)
	}
	return container, storage["jobs"].(*jobstore.Lifecycle)
}

func TestBuildResultHTTPRoutes(t *testing.T) {
	const name = "22222222-2222-4222-8222-222222222222"
	const id = "demo/" + name
	const base = "/apis/ebs/v1/projects/demo/buildresults"
	const path = base + "/" + name
	const header = `{"apiVersion":"ebs/v1","kind":"BuildResult","metadata":{"name":"` + name + `","namespace":"demo",
		"ownerReferences":[{"apiVersion":"ebs/v1","kind":"Build","name":"` + name + `","uid":"parent","controller":true}]},
		"status":{"specResults":`
	const payload = header + `{"kernel/kernel.spec":"Succeeded","kernel/haoc-kernel.spec":"BuildFailed"}}}`
	const empty = header + `{}}}`
	const metadata = `"metadata":{"name":"` + name + `","namespace":"demo","uid":"parent"}`
	const build = `{` + metadata + `,"spec":{"buildType":"incremental","publish":true},"status":{"phase":"Processing","stage":"publish"}}`
	const repo = `{` + metadata + `,"status":{"release":{"phase":"Ready"}}}`
	parent, release := build, repo
	var stored json.RawMessage
	missing := `{"found":false}`
	response := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	client := esclient.NewClientForTesting("http://es", &http.Client{Transport: confTransport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		switch r.Method + " " + r.URL.Path {
		case "GET /ebs-builds/_doc/" + id:
			if parent == "" {
				return response(404, `{"found":false}`)
			}
			return response(200, `{"_source":{"data":`+parent+`}}`)
		case "GET /ebs-rpmrepos/_doc/" + id:
			if release == "" {
				return response(503, "{}")
			}
			return response(200, `{"_source":{"data":`+release+`}}`)
		case "PUT /ebs-buildresults/_doc/" + id:
			if q.Get("op_type") != "create" || q.Get("refresh") != "wait_for" {
				t.Errorf("not create-only: %v", q)
			}
			if stored != nil {
				return response(409, "{}")
			}
			if err := json.NewDecoder(r.Body).Decode(&stored); err != nil {
				t.Error(err)
			}
			return response(201, `{"_seq_no":3,"_primary_term":1}`)
		case "GET /ebs-buildresults/_doc/" + id:
			if stored == nil {
				return response(404, missing)
			}
			return response(200, `{"_id":"`+id+`","_seq_no":3,"_primary_term":1,"_source":`+string(stored)+`}`)
		case "DELETE /ebs-buildresults/_doc/" + id:
			if q.Get("if_seq_no") != "3" || q.Get("if_primary_term") != "1" {
				t.Errorf("not a conditional delete: %v", q)
			}
			stored = nil
			return response(200, "{}")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			return response(500, "{}")
		}
	})})
	container, _ := testResourceRoutes(t, client)
	resolver := &genericapirequest.RequestInfoFactory{APIPrefixes: sets.NewString("apis")}
	handler := &genericapiserver.APIServerHandler{
		GoRestfulContainer: container,
		FullHandlerChain:   filters.WithRequestInfo(withImmutableReadOptions(withFieldProjection(container)), resolver),
	}
	installProjectAliasRoutes(&genericapiserver.GenericAPIServer{Handler: handler})
	request := func(method, target, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %.500s", method, target, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	for _, resource := range container.RegisteredWebServices() {
		for _, route := range resource.Routes() {
			if !strings.Contains(route.Path, "/buildresults") {
				continue
			}
			switch route.Method + " " + route.Path {
			case "POST /apis/ebs/v1/namespaces/{namespace}/buildresults",
				"GET /apis/ebs/v1/namespaces/{namespace}/buildresults/{name}",
				"DELETE /apis/ebs/v1/namespaces/{namespace}/buildresults/{name}":
			default:
				t.Errorf("unexpected route %s %s", route.Method, route.Path)
			}
		}
	}
	for _, invalid := range []string{
		strings.Replace(build, "parent", "other", 1),
		strings.Replace(build, "demo", "other", 1),
		strings.Replace(build, "incremental", "single", 1),
		strings.Replace(build, "true", "false", 1),
		strings.Replace(build, "Processing", "Aborted", 1),
		strings.Replace(build, `"stage":"publish"`, `"stage":"build"`, 1),
		strings.Replace(build, `"uid"`, `"deletionTimestamp":"2026-01-01T00:00:00Z","uid"`, 1),
	} {
		parent = invalid
		request("POST", base, payload, 422)
	}
	parent = ""
	if got := request("POST", base, payload, 404); !strings.Contains(got, `"kind":"builds"`) {
		t.Fatalf("missing parent not identified: %s", got)
	}
	parent = build
	release = ""
	request("POST", base, payload, 503)
	release = strings.Replace(repo, "Ready", "Creating", 1)
	request("POST", base, payload, 422)
	release = repo
	request("POST", base, header+`{"kernel/kernel.spec":{"status":"Succeeded"}}}}`, 400)
	request("POST", base, strings.Replace(payload, "Succeeded", "Skipped", 1), 422)
	padded := payload + strings.Repeat(" ", maxRequestBodyBytes-len(payload))
	request("POST", base, padded+" ", 413)
	if stored != nil {
		t.Fatal("rejected writes persisted a result")
	}
	var result ebsv1.BuildResult
	created := request("POST", base, padded, 201)
	if err := json.Unmarshal([]byte(created), &result); err != nil || result.UID == "" || result.ResourceVersion != "v1:3:1" {
		t.Fatalf("created result: %s, err=%v", created, err)
	}
	if got := request("POST", base, empty, 409); !strings.Contains(got, `"reason":"AlreadyExists"`) {
		t.Fatalf("unexpected conflict: %s", got)
	}
	request("GET", path+"?watch=true", "", 400)
	if projected := request("GET", path+"?includeFields=metadata", "", 200); strings.Contains(projected, `"status"`) || !strings.Contains(projected, string(result.UID)) {
		t.Fatalf("metadata projection: %s", projected)
	}
	got := request("GET", path, "", 200)
	if !strings.Contains(got, `"kernel/kernel.spec":"Succeeded"`) || !strings.Contains(got, `"kernel/haoc-kernel.spec":"BuildFailed"`) {
		t.Fatalf("lost sibling spec results: %s", got)
	}
	const version = "v1:3:1"
	pre := `{"preconditions":{"uid":"` + string(result.UID) + `","resourceVersion":"` + version + `"}}`
	request("DELETE", path, "{}", 400)
	request("DELETE", path, `{"preconditions":{"uid":"only"}}`, 400)
	request("DELETE", path, strings.Replace(pre, string(result.UID), "wrong", 1), 409)
	request("DELETE", path, strings.Replace(pre, version, "v1:2:1", 1), 409)
	request("DELETE", path, strings.Replace(pre, "{", `{"dryRun":["All"],`, 1), 200)
	request("GET", path, "", 200)
	request("DELETE", path, pre, 200)
	if got := request("GET", path, "", 404); !strings.Contains(got, name) || !strings.Contains(got, "buildresults") {
		t.Fatalf("missing result not identified: %s", got)
	}
	missing = `{"error":{"type":"index_not_found_exception"}}`
	request("GET", path, "", 503)
	request("POST", base, empty, 201)
	if got := request("GET", path, "", 200); !strings.Contains(got, `"specResults":{}`) {
		t.Fatalf("empty result not preserved: %s", got)
	}
}

func TestOldJobsHTTPRoutes(t *testing.T) {
	deletes := 0
	client := esclient.NewClientForTesting("http://es", &http.Client{Transport: confTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/ebs-oldjobs/_doc/project/job" {
			t.Fatalf("ES path=%s", r.URL.Path)
		}
		if r.Method == http.MethodPut {
			deletes++
			q := r.URL.Query()
			if q.Get("if_seq_no") != "99" || q.Get("if_primary_term") != "1" || q.Get("refresh") != "wait_for" {
				t.Fatalf("delete query=%s", r.URL.RawQuery)
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"_seq_no":100,"_primary_term":1}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"_id":"project/job","_seq_no":99,"_primary_term":1,"_source":{"data":{"apiVersion":"ebs/v1","kind":"Job","metadata":{"name":"job","namespace":"project","uid":"uid","resourceVersion":"123","labels":{"ebs.io/build-name":"build"}},"spec":{"priority":1},"status":{"phase":"Succeeded"}}}}`))}, nil
	})})
	container, _ := testResourceRoutes(t, client)
	methods := map[string][]string{}
	for _, service := range container.RegisteredWebServices() {
		for _, route := range service.Routes() {
			methods[route.Path] = append(methods[route.Path], route.Method)
		}
	}
	for _, path := range []string{"/apis/ebs/v1/oldjobs", "/apis/ebs/v1/namespaces/{namespace}/oldjobs"} {
		if strings.Join(methods[path], ",") != "GET" {
			t.Fatalf("route %s methods=%v", path, methods[path])
		}
	}
	namedMethods := methods["/apis/ebs/v1/namespaces/{namespace}/oldjobs/{name}"]
	if len(namedMethods) != 2 || !strings.Contains(strings.Join(namedMethods, ","), "GET") ||
		!strings.Contains(strings.Join(namedMethods, ","), "DELETE") {
		t.Fatalf("named OldJob methods=%v", namedMethods)
	}
	if strings.Join(methods["/apis/ebs/v1/namespaces/{namespace}/jobs/{name}/archive"], ",") != "GET,POST" {
		t.Fatalf("archive route=%v", methods)
	}
	for _, resource := range []string{"jobs", "oldjobs"} {
		path := "/apis/ebs/v1/namespaces/{namespace}/" + resource + "/{name}/finalizers"
		if strings.Join(methods[path], ",") != "PUT" {
			t.Fatalf("finalizer route %s: %v", path, methods[path])
		}
	}
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"?includeFields=metadata,status.phase", 200},
		{"?watch=true", 400}, {"?resourceVersion=123", 400}, {"?resourceVersionMatch=Exact", 400},
	} {
		r := httptest.NewRequest("GET", "/apis/ebs/v1/namespaces/project/oldjobs/job"+tc.query, nil)
		ctx := genericapirequest.WithRequestInfo(r.Context(), &genericapirequest.RequestInfo{IsResourceRequest: true, APIGroup: "ebs", APIVersion: "v1", Resource: "oldjobs", Namespace: "project", Name: "job", Verb: "get"})
		r = r.WithContext(genericapirequest.WithNamespace(ctx, "project"))
		w := httptest.NewRecorder()
		withImmutableReadOptions(withFieldProjection(container)).ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("query=%s status=%d body=%s", tc.query, w.Code, w.Body)
		}
		if tc.status == 200 && (!strings.Contains(w.Body.String(), `"resourceVersion":"v1:99:1"`) || strings.Contains(w.Body.String(), `"spec"`)) {
			t.Fatalf("projected Job=%s", w.Body)
		}
	}
	for _, tc := range []struct {
		body    string
		status  int
		deletes int
	}{
		{`{"preconditions":{"uid":"uid","resourceVersion":"v1:99:1"},"dryRun":["All"]}`, 200, 0},
		{`{}`, 200, 1},
		{`{"preconditions":{"uid":"uid","resourceVersion":"v1:99:1"}}`, 200, 2},
	} {
		r := httptest.NewRequest(http.MethodDelete, "/apis/ebs/v1/namespaces/project/oldjobs/job", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		ctx := genericapirequest.WithRequestInfo(r.Context(), &genericapirequest.RequestInfo{
			IsResourceRequest: true, APIGroup: "ebs", APIVersion: "v1", Resource: "oldjobs",
			Namespace: "project", Name: "job", Verb: "delete",
		})
		r = r.WithContext(genericapirequest.WithNamespace(ctx, "project"))
		w := httptest.NewRecorder()
		withImmutableReadOptions(withFieldProjection(container)).ServeHTTP(w, r)
		if w.Code != tc.status || deletes != tc.deletes {
			t.Fatalf("DELETE status=%d deletes=%d body=%s", w.Code, deletes, w.Body)
		}
	}
}

func TestGlobalJobRequestContextRemovesAliasNameScope(t *testing.T) {
	original := &genericapirequest.RequestInfo{
		IsResourceRequest: true,
		Path:              "/apis/ebs/v1/runners/runner-a/jobs",
		Verb:              "watch",
		APIPrefix:         "apis",
		APIGroup:          "ebs",
		APIVersion:        "v1",
		Resource:          "runners",
		Name:              "runner-a",
		Subresource:       "jobs",
	}
	ctx := genericapirequest.WithRequestInfo(context.Background(), original)
	ctx = globalJobRequestContext(ctx, "/apis/ebs/v1/jobs")

	got, ok := genericapirequest.RequestInfoFrom(ctx)
	if !ok || got == nil {
		t.Fatal("rewritten request info is missing")
	}
	if got.Path != "/apis/ebs/v1/jobs" || got.Resource != "jobs" || got.Name != "" || got.Subresource != "" {
		t.Fatalf("unexpected rewritten request info: %#v", got)
	}
	if got.Verb != "watch" || got.APIGroup != "ebs" || got.APIVersion != "v1" {
		t.Fatalf("rewritten request info lost API identity: %#v", got)
	}
	if original.Resource != "runners" || original.Name != "runner-a" || original.Subresource != "jobs" {
		t.Fatalf("original request info was mutated: %#v", original)
	}
}

func TestRunnerJobWatchIsLongRunning(t *testing.T) {
	check := runnerJobLongRunningCheck(nil)
	info := &genericapirequest.RequestInfo{Verb: "get", IsResourceRequest: true, Resource: "runners", Name: "runner-a", Subresource: "jobs"}
	tests := []struct {
		path string
		want bool
	}{
		{"/apis/ebs/v1/runners/runner-a/jobs?watch=true", true},
		{"/apis/ebs/v1/runners/runner-a/jobs?watch=1", true},
		{"/apis/ebs/v1/runners/runner-a/jobs?watch=false", false},
		{"/apis/ebs/v1/runners/runner-a/jobs", false},
		{"/apis/ebs/v1/runners/runner-a/status?watch=true", false},
	}
	for _, test := range tests {
		req := httptest.NewRequest("GET", test.path, nil)
		if got := check(req, info); got != test.want {
			t.Errorf("check(%q)=%v want %v", test.path, got, test.want)
		}
	}
}

type historyStorage struct {
	fakeStorage
	t       *testing.T
	resumed bool
}

func (s *historyStorage) GetList(_ context.Context, key string, opts storage.ListOptions, obj runtime.Object) error {
	if key != "/test/demo" || opts.Predicate.Label.String() != "ebs.io/package-name=rpm" {
		s.t.Fatalf("scope or selector lost: %s %v", key, opts.Predicate.Label)
	}
	out := obj.(*ebsv1.JobList)
	out.ResourceVersion = "42"
	add := func(name string, start int64) {
		job := ebsv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(time.Unix(30, 0))}}
		if start != 0 {
			job.Status.StartTime = metav1.NewTime(time.Unix(start, 0))
		}
		out.Items = append(out.Items, job)
	}
	if opts.Predicate.Continue == "" {
		if s.resumed && (opts.ResourceVersion != "42" || opts.ResourceVersionMatch != metav1.ResourceVersionMatchExact) {
			s.t.Fatalf("unexpected snapshot: %+v", opts)
		}
		add("a", 10)
		add("b", 20)
		out.Continue = "native"
		return nil
	}
	if opts.Predicate.Continue != "native" || opts.ResourceVersion != "" || opts.ResourceVersionMatch != "" {
		s.t.Fatalf("invalid native continuation: %+v", opts)
	}
	add("c", 20)
	add("d", 0)
	return nil
}

func TestProjectJobHistoryPagination(t *testing.T) {
	container, jobs := testResourceRoutes(t, esclient.NewClientForTesting("http://es", http.DefaultClient))
	db := &historyStorage{t: t}
	jobs.Storage.Storage = db
	handler := &genericapiserver.APIServerHandler{GoRestfulContainer: container}
	handler.FullHandlerChain = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := &genericapirequest.RequestInfo{IsResourceRequest: true, APIGroup: "ebs", APIVersion: "v1", Resource: "jobs", Namespace: "demo", Verb: "list"}
		container.ServeHTTP(w, r.WithContext(genericapirequest.WithRequestInfo(r.Context(), info)))
	})
	installProjectAliasRoutes(&genericapiserver.GenericAPIServer{Handler: handler})
	get := func(query string, status int) ebsv1.JobList {
		t.Helper()
		r := httptest.NewRequest("GET", "/apis/ebs/v1/projects/demo/jobs?"+query, nil)
		w := httptest.NewRecorder()
		withFieldProjection(container).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("query=%s status=%d body=%s", query, w.Code, w.Body)
		}
		var result ebsv1.JobList
		if status == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || strings.Contains(w.Body.String(), `"status"`) {
				t.Fatalf("projected response: %s", w.Body)
			}
		}
		return result
	}
	const filter = "labelSelector=ebs.io%2Fpackage-name%3Drpm&includeFields=metadata.name&limit=2"
	native := get(filter, 200)
	if native.Continue != "native" || native.Items[0].Name != "a" {
		t.Fatalf("default ordering changed: %+v", native)
	}
	const sorted = filter + "&sortBy=-status.startTime"
	first := get(sorted, 200)
	if len(first.Items) != 2 || first.Items[0].Name != "d" || first.Items[1].Name != "b" || first.Continue == "" || first.RemainingItemCount == nil || *first.RemainingItemCount != 2 {
		t.Fatalf("first page: %+v", first)
	}
	db.resumed = true
	second := get(sorted+"&continue="+first.Continue, 200)
	if len(second.Items) != 2 || second.Items[0].Name != "c" || second.Items[1].Name != "a" || second.Continue != "" || second.RemainingItemCount == nil || *second.RemainingItemCount != 0 {
		t.Fatalf("second page: %+v", second)
	}
	get(sorted+"&continue=invalid", 400)
	get(sorted+"&continue="+first.Continue+"&excludeFields=spec", 400)
	get(sorted+"&resourceVersion=42", 400)
	get(filter+"&sortBy=unknown", 400)
	get(sorted+"&watch=true", 400)
	get(sorted+"&sortBy=-status.startTime", 400)
	get(strings.Replace(sorted, "limit=2", "limit=101", 1), 400)
}
