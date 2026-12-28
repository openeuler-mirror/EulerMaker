package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	request "k8s.io/apiserver/pkg/endpoints/request"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/registry/rest"

	ebsv1 "ebs-api/ebs/v1"
	projectstore "ebs-apiserver/pkg/registry/ebs/project"
	"ebs-apiserver/pkg/storage/es"
	"ebs-apiserver/pkg/storage/esstore"
)

type latestBuildLister struct {
	rest.Lister
	t     *testing.T
	phase ebsv1.BuildPhase
	empty bool
	err   error
}

func (l *latestBuildLister) List(ctx context.Context, opts *internalversion.ListOptions) (runtime.Object, error) {
	l.t.Helper()
	if ns, _ := request.NamespaceFrom(ctx); ns != "project-a" {
		l.t.Fatalf("namespace = %q", ns)
	}
	if opts.Limit != 1 || (opts.FieldSelector == nil || opts.FieldSelector.String() != "metadata.deletionTimestamp=null") {
		l.t.Fatal("must query latest without phase filtering")
	}
	for _, test := range []struct {
		arch, typ string
		match     bool
	}{
		{"arch", "full", true}, {"arch", "incremental", true},
		{"arch", "specified", true}, {"arch", "single", false},
		{"other", "full", false},
	} {
		got := opts.LabelSelector.Matches(labels.Set{ebsv1.BuildTargetArchLabel: test.arch, ebsv1.BuildTypeLabel: test.typ})
		if got != test.match {
			l.t.Fatalf("selector mismatch for %+v", test)
		}
	}
	if l.err != nil {
		return nil, l.err
	}
	list := &ebsv1.BuildList{}
	if !l.empty {
		list.Items = []ebsv1.Build{{ObjectMeta: metav1.ObjectMeta{Name: "previous"}, Status: ebsv1.BuildStatus{Phase: l.phase}}}
	}
	return list, nil
}

func TestValidateLatestBuild(t *testing.T) {
	ctx := request.WithNamespace(context.Background(), "project-a")
	build := &ebsv1.Build{Spec: ebsv1.BuildSpec{Arch: "arch"}}
	for _, phase := range []ebsv1.BuildPhase{ebsv1.BuildPending, ebsv1.BuildPrepared, ebsv1.BuildProcessing, ebsv1.BuildSuccess, ebsv1.BuildFailed, ebsv1.BuildAborted, "", "Unknown"} {
		t.Run(string(phase), func(t *testing.T) {
			err := validateLatestBuild(ctx, &latestBuildLister{t: t, phase: phase}, build)
			if phase.IsTerminal() {
				if err != nil {
					t.Fatal(err)
				}
			} else if !apierrors.IsConflict(err) {
				t.Fatalf("expected Conflict, got %v", err)
			}
		})
	}
	if err := validateLatestBuild(ctx, &latestBuildLister{t: t, empty: true}, build); err != nil {
		t.Fatal(err)
	}
	want := apierrors.NewServiceUnavailable("unavailable")
	if err := validateLatestBuild(ctx, &latestBuildLister{t: t, err: want}, build); err != want {
		t.Fatalf("error not preserved: %v", err)
	}
}

func TestLimitedBuild(t *testing.T) {
	for _, typ := range []string{"", "full", "incremental", "specified", "single"} {
		if got := limitedBuild(&ebsv1.Build{Spec: ebsv1.BuildSpec{BuildType: ebsv1.BuildType(typ)}}); got != (typ != "single") {
			t.Fatalf("unexpected gate for %s", typ)
		}
	}
}

type fullBuildLister struct {
	rest.Lister
	t      *testing.T
	exists bool
	err    error
}

func (l *fullBuildLister) Exists(ctx context.Context, opts *internalversion.ListOptions) (bool, error) {
	l.t.Helper()
	if ns, _ := request.NamespaceFrom(ctx); ns != "project-a" {
		l.t.Fatalf("namespace = %q", ns)
	}
	for _, tc := range []struct {
		phase ebsv1.BuildPhase
		stage ebsv1.BuildStage
		match bool
	}{
		{ebsv1.BuildSuccess, ebsv1.BuildStagePublish, true},
		{ebsv1.BuildSuccess, ebsv1.BuildStageBuild, false},
		{ebsv1.BuildFailed, ebsv1.BuildStagePublish, false},
		{ebsv1.BuildSuccess, "", false},
	} {
		if got := opts.FieldSelector.Matches(fields.Set{"metadata.deletionTimestamp": "null", "status.phase": string(tc.phase), "status.stage": string(tc.stage)}); got != tc.match {
			l.t.Fatalf("published baseline selector mismatch for %+v", tc)
		}
	}
	for _, tc := range []struct {
		arch, typ string
		match     bool
	}{
		{"arch", "full", true}, {"arch", "incremental", false},
		{"other", "full", false},
	} {
		if got := opts.LabelSelector.Matches(labels.Set{ebsv1.BuildTargetArchLabel: tc.arch, ebsv1.BuildTypeLabel: tc.typ}); got != tc.match {
			l.t.Fatalf("selector mismatch for %+v", tc)
		}
	}
	return l.exists, l.err
}

func TestValidateFullBuildBaseline(t *testing.T) {
	ctx := request.WithNamespace(context.Background(), "project-a")
	for _, typ := range []string{"incremental", "specified"} {
		build := &ebsv1.Build{Spec: ebsv1.BuildSpec{BuildType: ebsv1.BuildType(typ), Arch: "arch"}}
		if err := validateFullBuildBaseline(ctx, &fullBuildLister{t: t, exists: true}, build); err != nil {
			t.Fatal(err)
		}
		err := validateFullBuildBaseline(ctx, &fullBuildLister{t: t}, build)
		status, ok := err.(*apierrors.StatusError)
		if !ok || status.ErrStatus.Code != http.StatusPreconditionFailed || status.ErrStatus.Reason != "FullBuildRequired" || status.ErrStatus.Message != "No complete full build exists yet for this project and target" {
			t.Fatalf("unexpected missing-baseline response: %v", err)
		}
		want := errors.New("existence query unavailable")
		if err := validateFullBuildBaseline(ctx, &fullBuildLister{t: t, err: want}, build); err != want {
			t.Fatalf("existence query error not preserved: %v", err)
		}
	}
	if err := validateFullBuildBaseline(ctx, &fullBuildLister{t: t}, &ebsv1.Build{Spec: ebsv1.BuildSpec{BuildType: "full"}}); err != nil {
		t.Fatal(err)
	}
}

type admissionRoundTripper func(*http.Request) (*http.Response, error)

func (f admissionRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestClaimManagerAttachesCreateHook(t *testing.T) {
	reads := 0
	client := es.NewClientForTesting("http://elasticsearch", &http.Client{Transport: admissionRoundTripper(
		func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || !strings.HasPrefix(req.URL.Path, "/ebs-builds/_doc/") {
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			reads++
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"found":false}`))}, nil
		})})
	store := esstore.New(client, "build", "Build", NewStorage().Resource.(*genericregistry.Store))
	manager := NewClaimManager(store, newCoordinationFake())
	ctx := request.WithNamespace(context.Background(), "project-a")
	build := testBuild("01234567-89ab-4cde-8fab-0123456789ab", "single")
	build.Spec.Packages = []string{"gcc"}
	build.UID = ""
	obj, err := store.Create(ctx, build, nil, &metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 || obj.(*ebsv1.Build).Status.Phase != ebsv1.BuildPending {
		t.Fatalf("reads = %d, created Build = %+v", reads, obj)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	manager.Run(ctx)
}

func TestCreateBuildGitRef(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		for _, tc := range []struct {
			name, typ, ref, packageName string
			wantField                   string
		}{
			{name: "single", typ: "single", ref: "refs/merge-requests/501/head", packageName: "gcc"},
			{name: "single spec", typ: "single", ref: "refs/merge-requests/501/head", packageName: "gcc/gcc.spec"},
			{name: "full", typ: "full", ref: "refs/heads/main", packageName: "gcc", wantField: "metadata.annotations[ebs.io/git-ref]"},
			{name: "incremental", typ: "incremental", ref: "refs/heads/main", packageName: "gcc", wantField: "metadata.annotations[ebs.io/git-ref]"},
			{name: "empty ref", typ: "single", packageName: "gcc", wantField: "metadata.annotations[ebs.io/git-ref]"},
			{name: "missing package", typ: "single", ref: "refs/heads/main", packageName: "unknown", wantField: "spec.packages[0]"},
		} {
			t.Run(fmt.Sprintf("%s/dryRun=%t", tc.name, dryRun), func(t *testing.T) {
				writes := 0
				client := es.NewClientForTesting("http://elasticsearch", &http.Client{Transport: admissionRoundTripper(
					func(req *http.Request) (*http.Response, error) {
						writes++
						return &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header),
							Body: io.NopCloser(strings.NewReader(`{"_seq_no":0,"_primary_term":1}`))}, nil
					})})
				store := esstore.New(client, "build", "Build", NewStorage().Resource.(*genericregistry.Store))
				project := &projectGetter{t: t}
				store.SetPrepareCreateHook(PrepareBuildInputs(defaultConfigGetter(t), project))
				build := testBuild("01234567-89ab-4cde-8fab-0123456789ab", tc.typ)
				build.Spec.Packages = []string{tc.packageName}
				build.Annotations = map[string]string{ebsv1.BuildGitRefAnnotation: tc.ref}
				opts := &metav1.CreateOptions{}
				if dryRun {
					opts.DryRun = []string{metav1.DryRunAll}
				}
				obj, err := store.Create(request.WithNamespace(context.Background(), "project-a"), build, nil, opts)
				if tc.wantField != "" {
					if !apierrors.IsInvalid(err) {
						t.Fatalf("expected Invalid, got %v", err)
					}
					status := err.(apierrors.APIStatus).Status()
					if status.Code != 422 || len(status.Details.Causes) != 1 || status.Details.Causes[0].Field != tc.wantField {
						t.Fatalf("unexpected status: %+v", status)
					}
					if writes != 0 {
						t.Fatalf("invalid request persisted: %d writes", writes)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				wantWrites := 1
				if dryRun {
					wantWrites = 0
				}
				if writes != wantWrites || project.calls != 1 || obj.(*ebsv1.Build).Annotations[ebsv1.BuildGitRefAnnotation] != tc.ref {
					t.Fatalf("writes=%d project reads=%d object=%+v", writes, project.calls, obj)
				}
			})
		}
	}
}

func TestAdmissionQueriesUseMinimalSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		buildType  string
		baseline   bool
		includes   []string
		data       string
		wantReason metav1.StatusReason
	}{
		{"incremental baseline", "incremental", true, nil, "exists", ""},
		{"specified baseline", "specified", true, nil, "exists", ""},
		{"missing baseline", "incremental", true, nil, "", "FullBuildRequired"},
		{"latest terminal", "full", false,
			[]string{"data.metadata.name", "data.status.phase"},
			`{"metadata":{"name":"previous"},"status":{"phase":"Success"}}`, ""},
		{"latest active", "full", false,
			[]string{"data.metadata.name", "data.status.phase"},
			`{"metadata":{"name":"previous"},"status":{"phase":"Processing"}}`, metav1.StatusReasonConflict},
		{"no previous build", "full", false,
			[]string{"data.metadata.name", "data.status.phase"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			searches := 0
			requests := 0
			client := es.NewClientForTesting("http://elasticsearch", &http.Client{Transport: admissionRoundTripper(
				func(req *http.Request) (*http.Response, error) {
					requests++
					body := `{}`
					switch req.URL.Path {
					case "/ebs-builds/_search":
						searches++
						body = `{"hits":{"hits":[]}}`
						if tc.data != "" {
							body = `{"hits":{"hits":[{"_id":"project-a/previous"}]}}`
						}
					case "/ebs-builds/_pit":
						body = `{"id":"pit-admission"}`
					case "/_search":
						searches++
						var query struct {
							Source es.SourceFilter `json:"_source"`
							Size   int64           `json:"size"`
						}
						if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(query.Source.Includes, tc.includes) || query.Size != 1 {
							t.Fatalf("query = %+v, want includes %v and size 1", query, tc.includes)
						}
						body = `{"hits":{"total":{"value":0},"hits":[]}}`
						if tc.data != "" {
							body = `{"hits":{"total":{"value":1},"hits":[{"_id":"project-a/previous",` +
								`"_seq_no":1,"_primary_term":1,"_source":{"data":` + tc.data + `}}]}}`
						}
					case "/_pit":
					default:
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
						Body: io.NopCloser(strings.NewReader(body))}, nil
				})})
			template := NewStorage()
			store := esstore.New(client, "build", "Build", template.Resource.(*genericregistry.Store))
			ctx := request.WithNamespace(context.Background(), "project-a")
			var err error
			if tc.baseline {
				err = validateFullBuildBaseline(ctx, store, testBuild("current", tc.buildType))
			} else {
				err = validateLatestBuild(ctx, store, testBuild("current", tc.buildType))
			}
			if tc.wantReason == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantReason != "" && apierrors.ReasonForError(err) != tc.wantReason {
				t.Fatalf("error = %v, want reason %s", err, tc.wantReason)
			}
			if searches != 1 {
				t.Fatalf("searches = %d, want 1", searches)
			}
			if tc.baseline && requests != 1 {
				t.Fatalf("baseline requests = %d, want 1", requests)
			}
		})
	}
}

func TestUnconfiguredBuildDoesNotAcquireClaim(t *testing.T) {
	for _, buildType := range []string{"single", "full", "incremental", "specified"} {
		t.Run(buildType, func(t *testing.T) {
			store := esstore.New(nil, "build", "Build", NewStorage().Resource.(*genericregistry.Store))
			calls := 0
			hook := PrepareBuildInputs(confGetter{obj: configForTest(ebsv1.BuildTargetContent{Targets: map[string]ebsv1.BuildTargetConfigEntry{}}), t: t}, &projectGetter{t: t})
			store.SetPrepareCreateHook(func(ctx context.Context, obj runtime.Object) error { calls++; return hook(ctx, obj) })
			store.SetCreateTransaction(func(context.Context, runtime.Object, bool, func() (runtime.Object, error)) (runtime.Object, error) {
				t.Fatal("invalid target acquired claim")
				return nil, nil
			})
			obj := &ebsv1.Build{ObjectMeta: metav1.ObjectMeta{Name: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "project-a"}, Spec: ebsv1.BuildSpec{BuildType: ebsv1.BuildType(buildType), Packages: []string{"gcc"}, Arch: "x86_64"}}
			_, err := store.Create(request.WithNamespace(context.Background(), "project-a"), obj, nil, &metav1.CreateOptions{})
			if !apierrors.IsInvalid(err) || calls != 1 {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

type confGetter struct {
	obj runtime.Object
	err error
	t   *testing.T
}

func (g confGetter) New() runtime.Object { return &ebsv1.Config{} }
func (g confGetter) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	if request.NamespaceValue(ctx) != "" || name != ebsv1.BuildTargetConfigName {
		g.t.Fatal("Config must be read cluster-wide")
	}
	return g.obj, g.err
}

func TestBuildTargetConfigCreateHook(t *testing.T) {
	conf := configForTest(ebsv1.BuildTargetContent{Targets: map[string]ebsv1.BuildTargetConfigEntry{"os": {Arches: map[string]ebsv1.BuildTargetArch{"arch": {Image: "build:v1"}}}}})
	for _, tc := range []struct {
		name string
		obj  runtime.Object
		err  error
		arch string
		code int
	}{
		{"allowed", conf, nil, "arch", 0},
		{"unsupported", conf, nil, "other", 422},
		{"empty", configForTest(ebsv1.BuildTargetContent{Targets: map[string]ebsv1.BuildTargetConfigEntry{}}), nil, "arch", 422},
		{"unavailable", nil, errors.New("unavailable"), "arch", 503},
		{"missing", nil, apierrors.NewNotFound(ebsv1.Resource("configs"), ebsv1.BuildTargetConfigName), "arch", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := &projectGetter{t: t}
			hook := PrepareBuildInputs(confGetter{tc.obj, tc.err, t}, parent)
			err := hook(request.WithNamespace(context.Background(), "project-a"), &ebsv1.Build{Spec: ebsv1.BuildSpec{Arch: tc.arch}})
			if tc.code == 0 {
				if err != nil || parent.calls != 1 {
					t.Fatalf("error=%v", err)
				}
				return
			}
			status, ok := err.(apierrors.APIStatus)
			if !ok || int(status.Status().Code) != tc.code || parent.calls != 1 {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func configForTest(spec ebsv1.BuildTargetContent) *ebsv1.Config {
	content, _ := json.Marshal(spec)
	return &ebsv1.Config{ObjectMeta: metav1.ObjectMeta{Name: ebsv1.BuildTargetConfigName}, Spec: ebsv1.ConfigSpec{Content: string(content)}}
}

type projectGetter struct {
	t           *testing.T
	err         error
	calls       int
	projectType string
	purpose     string
}

func (g *projectGetter) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	g.calls++
	if ns, _ := request.NamespaceFrom(ctx); ns != "" || name != "project-a" {
		g.t.Fatalf("unexpected project GET: namespace=%q name=%q", ns, name)
	}
	project := &ebsv1.Project{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{ebsv1.ProjectTypeLabel: g.projectType}},
		Spec:       ebsv1.ProjectSpec{Distro: "os", BuildArches: []string{"arch", "x86_64"}, PackageRepos: []ebsv1.PackageRepo{{Name: "gcc"}, {Name: "bash"}}},
	}
	if g.purpose != "" {
		project.Labels[ebsv1.BuildPurposeLabel] = g.purpose
	}
	return project, g.err
}

func TestPrepareBuildPurpose(t *testing.T) {
	for _, buildType := range ebsv1.BuildTypeValues() {
		for _, purpose := range []string{"", ebsv1.BuildPurposeGating} {
			for _, input := range []map[string]string{nil, {ebsv1.BuildPurposeLabel: "gating"}, {ebsv1.BuildPurposeLabel: ""}} {
				build := testBuild("01234567-89ab-4cde-8fab-0123456789ab", buildType)
				build.Spec.Packages = []string{"gcc"}
				build.Labels = input
				project := &projectGetter{t: t, purpose: purpose}
				prepare := PrepareBuildInputs(defaultConfigGetter(t), project)
				if err := prepare(request.WithNamespace(context.Background(), "project-a"), build); err != nil {
					t.Fatal(err)
				}
				got, exists := build.Labels[ebsv1.BuildPurposeLabel]
				if got != purpose || exists != (purpose != "") || project.calls != 1 {
					t.Fatalf("type=%s projectPurpose=%q labels=%v reads=%d", buildType, purpose, build.Labels, project.calls)
				}
			}
		}
	}
}

func TestCreateBuildResolvedInputs(t *testing.T) {
	for _, projectType := range []string{ebsv1.ProjectTypeCommunity, ebsv1.ProjectTypePersonal} {
		for _, buildType := range ebsv1.BuildTypeValues() {
			for _, input := range []string{`{}`, `{"priority":0}`, `{"priority":-10}`, `{"priority":100}`} {
				for _, dryRun := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/dryRun=%t", projectType, buildType, input, dryRun), func(t *testing.T) {
						build := testBuild("01234567-89ab-4cde-8fab-0123456789ab", buildType)
						if err := json.Unmarshal([]byte(input), &build.Spec); err != nil {
							t.Fatal(err)
						}
						build.Spec.Packages = []string{"gcc"}
						want := int64(0)
						if build.Spec.Priority != nil {
							want = *build.Spec.Priority
						} else if projectType == ebsv1.ProjectTypeCommunity {
							want = 5
						}
						writes := 0
						client := es.NewClientForTesting("http://elasticsearch", &http.Client{Transport: admissionRoundTripper(
							func(req *http.Request) (*http.Response, error) {
								writes++
								var doc struct {
									Data ebsv1.Build `json:"data"`
								}
								if err := json.NewDecoder(req.Body).Decode(&doc); err != nil {
									t.Fatal(err)
								}
								if doc.Data.Spec.Priority == nil || *doc.Data.Spec.Priority != want {
									t.Fatalf("persisted priority = %v, want %d", doc.Data.Spec.Priority, want)
								}
								if doc.Data.Labels[ebsv1.BuildPurposeLabel] != ebsv1.BuildPurposeGating {
									t.Fatalf("persisted purpose = %v", doc.Data.Labels)
								}
								return &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header),
									Body: io.NopCloser(strings.NewReader(`{"_seq_no":0,"_primary_term":1}`))}, nil
							})})
						store := esstore.New(client, "build", "Build", NewStorage().Resource.(*genericregistry.Store))
						project := &projectGetter{t: t, projectType: projectType, purpose: ebsv1.BuildPurposeGating}
						store.SetPrepareCreateHook(PrepareBuildInputs(defaultConfigGetter(t), project))
						opts := &metav1.CreateOptions{}
						wantWrites := 1
						if dryRun {
							opts.DryRun = []string{metav1.DryRunAll}
							wantWrites = 0
						}
						obj, err := store.Create(request.WithNamespace(context.Background(), "project-a"), build, nil, opts)
						if err != nil {
							t.Fatal(err)
						}
						priority := obj.(*ebsv1.Build).Spec.Priority
						if priority == nil || *priority != want || writes != wantWrites || project.calls != 1 {
							t.Fatalf("priority=%v want=%d writes=%d projectReads=%d", priority, want, writes, project.calls)
						}
						if obj.(*ebsv1.Build).Labels[ebsv1.BuildPurposeLabel] != ebsv1.BuildPurposeGating {
							t.Fatalf("returned purpose = %v", obj.(*ebsv1.Build).Labels)
						}
					})
				}
			}
		}
	}
}

func TestPrepareBuildInputsProjectProjection(t *testing.T) {
	for _, typ := range []ebsv1.BuildType{"full", "incremental", "single", "specified"} {
		t.Run(string(typ), func(t *testing.T) {
			build := &ebsv1.Build{Spec: ebsv1.BuildSpec{BuildType: typ, Arch: "arch"}}
			want := "data.metadata.labels,data.spec.distro,data.spec.buildArches"
			repos := ""
			if typ == "single" || typ == "specified" {
				want += ",data.spec.packageRepos.name"
				repos = `,"packageRepos":[{"name":"gcc"}]`
				build.Spec.Packages = []string{"gcc/gcc.spec"}
			}
			client := es.NewClientForTesting("http://elasticsearch", &http.Client{Transport: admissionRoundTripper(
				func(req *http.Request) (*http.Response, error) {
					if got := req.URL.Query().Get("_source_includes"); got != want {
						t.Fatalf("project fields = %q, want %q", got, want)
					}
					body := fmt.Sprintf(`{"_source":{"data":{
						"metadata":{"labels":{"%s":"community","%s":"gating"}},
						"spec":{"distro":"os","buildArches":["arch"]%s}
					}}}`, ebsv1.ProjectTypeLabel, ebsv1.BuildPurposeLabel, repos)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				},
			)})
			projects := esstore.New(client, "project", "Project", projectstore.NewStorage().Resource.(*genericregistry.Store))
			ctx := request.WithNamespace(context.Background(), "project-a")
			if err := PrepareBuildInputs(defaultConfigGetter(t), projects)(ctx, build); err != nil {
				t.Fatal(err)
			}
			if build.Spec.Priority == nil || *build.Spec.Priority != 5 || build.Labels[ebsv1.BuildPurposeLabel] != ebsv1.BuildPurposeGating {
				t.Fatal("projected Project lost priority or purpose")
			}
		})
	}
}

func TestValidateProjectPackages(t *testing.T) {
	for _, typ := range []string{"single", "specified", "full", "incremental"} {
		for _, missing := range []bool{false, true} {
			t.Run(typ+"/"+map[bool]string{true: "missing", false: "valid"}[missing], func(t *testing.T) {
				g := &projectGetter{t: t}
				packages := []string{"gcc/gcc.spec", "bash", "gcc/extra.spec"}
				if missing {
					packages = append(packages, "unknown", "")
				}
				b := &ebsv1.Build{ObjectMeta: metav1.ObjectMeta{Name: "build-a"}, Spec: ebsv1.BuildSpec{BuildType: ebsv1.BuildType(typ), Arch: "arch", Packages: packages}}
				err := PrepareBuildInputs(defaultConfigGetter(t), g)(request.WithNamespace(context.Background(), "project-a"), b)
				checked := typ == "single" || typ == "specified"
				if checked && missing {
					if !apierrors.IsInvalid(err) {
						t.Fatalf("expected Invalid, got %v", err)
					}
					causes := err.(apierrors.APIStatus).Status().Details.Causes
					if len(causes) != 2 || causes[0].Field != "spec.packages[3]" || causes[1].Field != "spec.packages[4]" {
						t.Fatalf("unexpected causes: %#v", causes)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				wantCalls := 1
				if g.calls != wantCalls {
					t.Fatalf("GET count = %d, want %d", g.calls, wantCalls)
				}
			})
		}
	}
}

func TestProjectReadErrorsPreserved(t *testing.T) {
	for _, err := range []error{apierrors.NewNotFound(ebsv1.Resource("projects"), "project-a"), apierrors.NewServiceUnavailable("unavailable"), context.Canceled} {
		g := &projectGetter{t: t, err: err}
		b := &ebsv1.Build{Spec: ebsv1.BuildSpec{BuildType: "single", Packages: []string{"gcc"}}}
		if got := PrepareBuildInputs(defaultConfigGetter(t), g)(request.WithNamespace(context.Background(), "project-a"), b); got != err {
			t.Fatalf("got %v, want original %v", got, err)
		}
	}
}

func defaultConfigGetter(t *testing.T) confGetter {
	return confGetter{t: t, obj: configForTest(ebsv1.BuildTargetContent{Targets: map[string]ebsv1.BuildTargetConfigEntry{
		"os": {Arches: map[string]ebsv1.BuildTargetArch{"arch": {Image: "build:v1"}}},
	}})}
}
