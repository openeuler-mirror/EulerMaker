package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/generic"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kube-openapi/pkg/validation/spec"

	ebsv1 "ebs-api/ebs/v1"
	iamv1 "ebs-api/iam/v1"
	ebsapi "ebs-apiserver/pkg/apis/ebs"
	iamapi "ebs-apiserver/pkg/apis/iam"
	buildstore "ebs-apiserver/pkg/registry/ebs/build"
	buildgraphstore "ebs-apiserver/pkg/registry/ebs/buildgraph"
	buildinfostore "ebs-apiserver/pkg/registry/ebs/buildinfo"
	buildresultstore "ebs-apiserver/pkg/registry/ebs/buildresult"
	configstore "ebs-apiserver/pkg/registry/ebs/config"
	jobstore "ebs-apiserver/pkg/registry/ebs/job"
	projectstore "ebs-apiserver/pkg/registry/ebs/project"
	rpmrepostore "ebs-apiserver/pkg/registry/ebs/rpmrepo"
	runnerstore "ebs-apiserver/pkg/registry/ebs/runner"
	"ebs-apiserver/pkg/registry/ebs/scopedresource"
	scriptstore "ebs-apiserver/pkg/registry/ebs/script"
	snapshotstore "ebs-apiserver/pkg/registry/ebs/snapshot"
	esclient "ebs-apiserver/pkg/storage/es"
	"ebs-apiserver/pkg/storage/esstore"
)

func TestEBSSchemeRegistration(t *testing.T) {
	for _, tc := range []struct {
		version  string
		register func(*runtime.Scheme) error
	}{
		{"v1", ebsv1.AddToScheme},
		{runtime.APIVersionInternal, ebsapi.AddToScheme},
	} {
		scheme := runtime.NewScheme()
		if err := tc.register(scheme); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"Config", "Script", "Project", "Snapshot", "Build", "BuildInfo", "BuildGraph", "BuildResult", "RpmRepo", "Job", "Runner"} {
			for _, suffix := range []string{"", "List"} {
				gvk := schema.GroupVersionKind{Group: ebsapi.GroupName, Version: tc.version, Kind: kind + suffix}
				for _, registered := range []*runtime.Scheme{scheme, Scheme} {
					if _, err := registered.New(gvk); err != nil {
						t.Fatalf("create %s: %v", gvk, err)
					}
				}
			}
		}
	}
}

func TestIAMSchemeRegistration(t *testing.T) {
	for _, tc := range []struct {
		version  string
		register func(*runtime.Scheme) error
	}{
		{"v1", iamv1.AddToScheme},
		{runtime.APIVersionInternal, iamapi.AddToScheme},
	} {
		scheme := runtime.NewScheme()
		if err := tc.register(scheme); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"User", "UserList", "MachineAccount", "MachineAccountList"} {
			gvk := schema.GroupVersionKind{Group: iamapi.GroupName, Version: tc.version, Kind: kind}
			for _, registered := range []*runtime.Scheme{scheme, Scheme} {
				if _, err := registered.New(gvk); err != nil {
					t.Fatalf("create %s: %v", gvk, err)
				}
			}
		}
	}
}

func TestCompleteLoadsElasticsearchAPIKey(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("encoded-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := NewEulerMakerServerOptions()
	opts.EsAPIKeyFile = keyFile
	if err := opts.Complete(); err != nil {
		t.Fatalf("complete options: %v", err)
	}
	if opts.esConfig.APIKey != "encoded-key" {
		t.Fatal("Elasticsearch API key was not loaded")
	}
}

func TestOpenAPIDefinitionsExposeObjectFields(t *testing.T) {
	definitions := getOpenAPIDefinitions(func(path string) spec.Ref {
		return spec.MustCreateRef("#/components/schemas/" + path)
	})
	tests := map[string][]string{
		"ebs-api/ebs/v1.BuildResult":             {"metadata", "status"},
		"ebs-api/ebs/v1.BuildResultStatus":       {"specResults"},
		"ebs-api/ebs/v1.RpmRepoRepositoryStatus": {"repositoryUID", "contentURL"},
		"ebs-api/ebs/v1.RpmRepoReleaseStatus":    {"phase", "contentURL"},
		"ebs-api/ebs/v1.PackageRepo":             {"name", "url", "ref"},
		"ebs-api/ebs/v1.PackageRepoError":        {"code", "message", "retryable"},
		"ebs-api/ebs/v1.PackageRepoStatus":       {"cloneURL", "commitID", "error", "sourceManifest", "sources"},
		"ebs-api/ebs/v1.SourceManifest":          {"present", "version", "sources", "exports"},
		"ebs-api/ebs/v1.SourceRepository":        {"name", "url", "ref", "commitID", "refFrom"},
		"ebs-api/ebs/v1.SourceRefFrom":           {"source", "manifestSource"},
		"ebs-api/ebs/v1.SourceStatus":            {"originURL", "commitID", "cloneURL", "error", "refValue"},
		"ebs-api/ebs/v1.RunnerSpec":              {"instanceID", "taints"},
		"ebs-api/ebs/v1.BuildGraphNode":          {"version", "inDep", "outDep", "installInDep", "bootstrapBreak"},
		"ebs-api/ebs/v1.VersionConstraint":       {"gt", "ge", "eq", "le", "lt"},
		"ebs-api/ebs/v1.BootstrapRepo":           {"name", "url"},
		"ebs-api/ebs/v1.BuildSpec":               {"arch", "publish", "packages"},
		"ebs-api/ebs/v1.BuildInfoSpec":           {"bootstrapRepos", "buildPayload"},
		"ebs-api/ebs/v1.BuildInfoStatus":         {"specResults"},
		"ebs-api/ebs/v1.BaseBuildRef":            {"name"},
		"ebs-api/ebs/v1.BuildStatus":             {"phase", "stage", "startTime", "endTime", "baseBuildRef", "conditions"},
		"ebs-api/ebs/v1.ProjectSpec":             {"displayName", "distro", "buildArches", "packageRepos", "bootstrapRepos"},
		"ebs-api/ebs/v1.BuildResourceContent":    {"default", "packages"},
		"ebs-api/ebs/v1.PackageResourceConfig":   {"default", "arches"},
		"ebs-api/ebs/v1.JobSpec":                 {"priority", "runtime", "runtimeSpec", "payload"},
		"ebs-api/ebs/v1.SourcePlan":              {"version", "manifest_present", "sources", "exports"},
		"ebs-api/ebs/v1.SourcePlanSource":        {"name", "origin_url", "clone_url", "commit_id"},
		"ebs-api/ebs/v1.SnapshotSpec":            {"packageRepos"},
		"ebs-api/ebs/v1.SnapshotStatus":          {"phase", "conditions", "packageRepoStatuses"},
		"ebs-api/ebs/v1.RunnerStatus":            {"phase", "capacity", "heartbeat"},
		"ebs-api/iam/v1.UserSpec":                {"enabled", "scopes", "email", "quota"},
		"ebs-api/iam/v1.UserQuota":               {"projects"},
		"ebs-api/iam/v1.MachineAccount":          {"apiVersion", "kind", "metadata", "spec"},
	}
	for name, fields := range tests {
		definition, ok := definitions[name]
		if !ok {
			t.Errorf("OpenAPI definition %q is missing", name)
			continue
		}
		for _, field := range fields {
			if _, ok := definition.Schema.Properties[field]; !ok {
				t.Errorf("OpenAPI definition %q is missing property %q", name, field)
			}
		}
	}
	values := definitions["ebs-api/ebs/v1.BuildResultStatus"].Schema.Properties["specResults"].AdditionalProperties
	if values == nil || values.Schema == nil || !values.Schema.Type.Contains("string") {
		t.Error("BuildResult specResults must map spec keys to strings")
	}
}

func TestCodecsUseStrictDecoding(t *testing.T) {
	tests := []string{
		`{"apiVersion":"ebs/v1","kind":"Runner","metadata":{"name":"runner-a"},"spec":{"unknown":true}}`,
		`{"apiVersion":"ebs/v1","kind":"Runner","metadata":{"name":"runner-a"},"spec":{"arch":1}}`,
		`{"apiVersion":"other/v1","kind":"Runner","metadata":{"name":"runner-a"}}`,
	}
	for _, data := range tests {
		if _, _, err := Codecs.UniversalDeserializer().Decode([]byte(data), nil, nil); err == nil {
			t.Errorf("expected strict decoding to reject %s", data)
		}
	}
}

func TestBuildInfoSpecResultsDecoding(t *testing.T) {
	data := []byte(`{"apiVersion":"ebs/v1","kind":"BuildInfo","metadata":{"name":"build-a","namespace":"project-a"},"status":{"specResults":{"gcc/gcc.spec":{"specName":"gcc","status":"InstallFailed"},"glibc/glibc.spec":{"status":"PrepareFailed"}}}}`)
	obj, _, err := Codecs.UniversalDeserializer().Decode(data, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	info := obj.(*ebsv1.BuildInfo)
	want := ebsv1.SpecResults{
		"gcc/gcc.spec":     {SpecName: "gcc", Status: ebsv1.SpecInstallFailed},
		"glibc/glibc.spec": {Status: ebsv1.SpecPrepareFailed},
	}
	if !reflect.DeepEqual(info.Status.SpecResults, want) {
		t.Fatalf("decoded spec results = %+v, want %+v", info.Status.SpecResults, want)
	}
}

func TestResourceStorageConstruction(t *testing.T) {
	for _, tt := range []struct {
		resource      string
		kind          string
		newStorage    func() *scopedresource.Storage
		clusterScoped bool
		hasStatus     bool
	}{
		{"configs", "Config", configstore.NewStorage, true, false},
		{"scripts", "Script", scriptstore.NewStorage, true, false},
		{"projects", "Project", projectstore.NewStorage, true, true},
		{"snapshots", "Snapshot", snapshotstore.NewStorage, false, true},
		{"builds", "Build", buildstore.NewStorage, false, true},
		{"buildinfos", "BuildInfo", buildinfostore.NewStorage, false, true},
		{"buildgraphs", "BuildGraph", buildgraphstore.NewStorage, false, true},
		{"buildresults", "BuildResult", buildresultstore.NewStorage, false, false},
		{"rpmrepos", "RpmRepo", rpmrepostore.NewStorage, false, true},
		{"jobs", "Job", jobstore.NewStorage, false, true},
		{"runners", "Runner", runnerstore.NewStorage, true, true},
	} {
		t.Run(tt.resource, func(t *testing.T) {
			stores := tt.newStorage()
			resource := stores.Resource.(*genericregistry.Store)
			for _, suffix := range []string{"", "List"} {
				want, err := Scheme.New(ebsv1.SchemeGroupVersion.WithKind(tt.kind + suffix))
				if err != nil {
					t.Fatal(err)
				}
				obj := resource.New()
				if suffix == "List" {
					obj = resource.NewList()
				}
				if reflect.TypeOf(obj) != reflect.TypeOf(want) {
					t.Fatalf("object type = %T, want %T", obj, want)
				}
			}
			if resource.NamespaceScoped() != !tt.clusterScoped {
				t.Fatalf("namespace scoped = %v", resource.NamespaceScoped())
			}
			if (stores.Status != nil) != tt.hasStatus {
				t.Fatalf("status storage = %v, want present = %v", stores.Status, tt.hasStatus)
			}
			for _, namespace := range []string{"", "project-a"} {
				ctx := genericapirequest.WithNamespace(context.Background(), namespace)
				wantRoot := "/registry/ebs/" + tt.resource
				if !tt.clusterScoped && namespace != "" {
					wantRoot += "/" + namespace
				}
				if root := resource.KeyRootFunc(ctx); root != wantRoot {
					t.Fatalf("key root = %q, want %q", root, wantRoot)
				}
				key, err := resource.KeyFunc(ctx, "example")
				if err != nil || key != wantRoot+"/example" {
					t.Fatalf("key = %q, error = %v", key, err)
				}
				if stores.Status != nil {
					status := stores.Status.(*genericregistry.Store)
					statusKey, err := status.KeyFunc(ctx, "example")
					if err != nil || statusKey != key || status.NamespaceScoped() != resource.NamespaceScoped() {
						t.Fatalf("status storage scope or key differs: key = %q, error = %v", statusKey, err)
					}
				}
			}
		})
	}
}

func TestCompleteStoreInitializesStatusStorage(t *testing.T) {
	storeOptions := &generic.StoreOptions{RESTOptions: testRESTOptions()}

	tests := []struct {
		name  string
		store *genericregistry.Store
	}{
		{name: "projects/status", store: projectstore.NewStorage().Status.(*genericregistry.Store)},
		{name: "snapshots/status", store: snapshotstore.NewStorage().Status.(*genericregistry.Store)},
		{name: "builds/status", store: buildstore.NewStorage().Status.(*genericregistry.Store)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.store.Storage.Storage != nil {
				t.Fatalf("expected storage to start unset")
			}
			if err := completeStore(tt.store, storeOptions); err != nil {
				t.Fatalf("complete store: %v", err)
			}
			if tt.store.Storage.Storage == nil {
				t.Fatalf("expected storage to be initialized")
			}
		})
	}
}

func TestEnableIAMFlag(t *testing.T) {
	opts := NewEulerMakerServerOptions()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	opts.AddFlags(fs)
	if err := fs.Parse([]string{"--enable-iam"}); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	if !opts.EnableIAM {
		t.Fatal("--enable-iam did not enable IAM")
	}
}

func TestConfigRequestBodyLimit(t *testing.T) {
	opts := NewEulerMakerServerOptions()
	opts.InsecureAllowUnauthenticatedClients = true
	opts.RecommendedOptions.SecureServing.BindPort = 0
	config, err := opts.Config()
	if err != nil {
		t.Fatal(err)
	}
	if got := config.MaxRequestBodyBytes; got != 5<<20 {
		t.Fatalf("request body limit = %d, want 5 MiB", got)
	}
}

func TestInternalClientCARequired(t *testing.T) {
	opts := NewEulerMakerServerOptions()
	if err := opts.validateInternalClientAuthentication(); err == nil {
		t.Fatal("missing internal client CA was accepted")
	}
	opts.InsecureAllowUnauthenticatedClients = true
	if err := opts.validateInternalClientAuthentication(); err != nil {
		t.Fatal(err)
	}
}

func TestProtectProjectOwners(t *testing.T) {
	for _, tc := range []struct {
		name    string
		role    string
		enabled bool
		timeout bool
		code    int32
	}{
		{"another active owner", "owner", true, false, 0},
		{"builder is not an owner", "builder", true, false, 403},
		{"disabled owner", "owner", false, false, 403},
		{"partial search", "owner", true, true, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/ebs-users/_doc/alice":
					if r.Method != http.MethodGet {
						t.Errorf("unexpected user write: %s", r.Method)
					}
					fmt.Fprint(w, `{"_seq_no":1,"_primary_term":1,"_source":{"data":{"metadata":{"name":"alice","uid":"a"},"spec":{"enabled":true,"scopes":["ebs:user"]}}}}`)
				case "/ebs-users/_doc/bob":
					fmt.Fprintf(w, `{"_source":{"data":{"metadata":{"name":"bob","uid":"b"},"spec":{"enabled":%t}}}}`, tc.enabled)
				case "/ebs-projects/_pit":
					fmt.Fprint(w, `{"id":"pit"}`)
				case "/_search":
					body, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(body), "ebs.io/member-user.alice") || !strings.Contains(string(body), "data.metadata.labels") {
						t.Errorf("unexpected project query: %s", body)
					}
					fmt.Fprintf(w, `{"timed_out":%t,"hits":{"total":{"value":2},"hits":[
						{"_source":{"data":{"metadata":{"name":"first","labels":{"ebs.io/member-user.alice":"owner","ebs.io/member-user.bob":"owner"}}}}},
						{"_source":{"data":{"metadata":{"name":"second","labels":{"ebs.io/member-user.alice":"owner","ebs.io/member-user.bob":"%s"}}}}}
					]}}`, tc.timeout, tc.role)
				case "/_pit":
					fmt.Fprint(w, `{"succeeded":true}`)
				default:
					t.Errorf("unexpected request: %s", r.URL)
				}
			}))
			defer server.Close()
			client := esclient.NewClientForTesting(server.URL, server.Client())
			projects := esstore.New(client, "project", "Project", projectstore.NewStorage().Resource.(*genericregistry.Store))
			_, users, _ := CreateIAMAPIGroupInfo(client)
			protectProjectOwners(client, projects, users)
			ctx := genericapirequest.WithNamespace(context.Background(), "")
			dryRun := []string{metav1.DryRunAll}
			obj, err := users.Get(ctx, "alice", &metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			*obj.(*iamv1.User).Spec.Enabled = false
			_, _, updateErr := users.Update(ctx, "alice", rest.DefaultUpdatedObjectInfo(obj), nil, nil, false, &metav1.UpdateOptions{DryRun: dryRun})
			_, _, deleteErr := users.Delete(ctx, "alice", nil, &metav1.DeleteOptions{DryRun: dryRun})
			for action, err := range map[string]error{"disable": updateErr, "delete": deleteErr} {
				if tc.code == 0 && err == nil {
					continue
				}
				if status, ok := err.(apierrors.APIStatus); !ok || status.Status().Code != tc.code {
					t.Errorf("%s: got %v, want code %d", action, err, tc.code)
				} else if tc.code == 403 && !apierrors.HasStatusCause(err, "LastProjectOwner") {
					t.Errorf("%s: missing LastProjectOwner cause: %v", action, err)
				}
			}
		})
	}
}

func TestIAMStorageUsesESWithoutWatch(t *testing.T) {
	client := esclient.NewClientForTesting("http://unused", http.DefaultClient)
	group, _, _ := CreateIAMAPIGroupInfo(client)
	users := group.VersionedResourcesStorageMap["v1"]["users"]
	if users == nil {
		t.Fatal("users storage was not installed")
	}
	if _, ok := users.(rest.Watcher); ok {
		t.Fatal("users unexpectedly implements watch")
	}
	machines := group.VersionedResourcesStorageMap["v1"]["machineaccounts"]
	if machines == nil {
		t.Fatal("machineaccounts storage was not installed")
	}
	if _, ok := machines.(rest.Creater); ok {
		t.Fatal("machineaccounts unexpectedly implements create")
	}
	if _, ok := machines.(rest.Patcher); !ok {
		t.Fatal("machineaccounts must support update and patch")
	}
}

func testRESTOptions() generic.RESTOptions {
	return generic.RESTOptions{
		StorageConfig: &storagebackend.ConfigForResource{
			Config: storagebackend.Config{
				Codec: Codecs.LegacyCodec(ebsv1.SchemeGroupVersion),
				EncodeVersioner: runtime.NewMultiGroupVersioner(
					ebsv1.SchemeGroupVersion,
					schema.GroupKind{Group: ebsapi.GroupName},
				),
			},
		},
		Decorator:      fakeStorageDecorator,
		ResourcePrefix: "test",
	}
}

func TestStorageCapabilitiesFollowPrimaryStore(t *testing.T) {
	apiGroup, claims, err := CreateAPIGroupInfo(
		testRESTOptions(),
		esclient.NewClientForTesting("http://unused", http.DefaultClient),
	)
	if err != nil {
		t.Fatalf("create API group info: %v", err)
	}
	storageMap := apiGroup.VersionedResourcesStorageMap["v1"]
	if claims == nil {
		t.Fatal("Build claim manager was not returned")
	}
	if _, ok := storageMap["builds"].(*esstore.Store); !ok {
		t.Fatalf("Build route storage = %T, want *esstore.Store", storageMap["builds"])
	}
	for _, resource := range []string{"configs", "scripts"} {
		store := storageMap[resource]
		if store == nil {
			t.Errorf("%s must register API storage", resource)
			continue
		}
		if _, ok := store.(rest.Lister); !ok {
			t.Errorf("%s must implement list", resource)
		}
		if _, ok := store.(rest.CreaterUpdater); !ok {
			t.Errorf("%s must implement create and update", resource)
		}
		if _, ok := store.(rest.Watcher); ok {
			t.Errorf("%s must not implement watch", resource)
		}
		if _, ok := store.(rest.CollectionDeleter); !ok {
			t.Errorf("%s must implement collection delete", resource)
		}
		if _, ok := store.(rest.GracefulDeleter); !ok {
			t.Errorf("%s must implement delete", resource)
		}
	}

	if storageMap["buildresults/status"] != nil {
		t.Error("BuildResult must not expose a status subresource")
	}
	for _, resource := range []string{"projects", "snapshots", "builds", "buildinfos", "buildgraphs", "buildresults", "rpmrepos"} {
		if _, ok := storageMap[resource].(rest.Watcher); ok {
			t.Errorf("%s unexpectedly implements watch", resource)
		}
	}
	for _, resource := range []string{"jobs", "runners"} {
		if _, ok := storageMap[resource].(rest.Watcher); !ok {
			t.Errorf("%s must implement watch", resource)
		}
	}
	for _, resource := range []string{"jobs/status", "runners/status"} {
		status := storageMap[resource]
		if _, ok := status.(rest.Getter); !ok {
			t.Errorf("%s must implement get", resource)
		}
		if _, ok := status.(rest.Updater); !ok {
			t.Errorf("%s must implement update", resource)
		}
		if _, ok := status.(rest.Creater); ok {
			t.Errorf("%s unexpectedly implements create", resource)
		}
		if _, ok := status.(rest.Lister); ok {
			t.Errorf("%s unexpectedly implements list", resource)
		}
		if _, ok := status.(rest.Watcher); ok {
			t.Errorf("%s unexpectedly implements watch", resource)
		}
		if _, ok := status.(rest.GracefulDeleter); ok {
			t.Errorf("%s unexpectedly implements delete", resource)
		}
	}
	if _, ok := storageMap["builds/release-admission"].(rest.Connecter); !ok {
		t.Error("builds/release-admission must implement rest.Connecter")
	}
	if _, ok := storageMap["builds/abort"].(rest.Connecter); !ok {
		t.Error("builds/abort must implement rest.Connecter")
	}
	if _, ok := storageMap["jobs/abort"].(rest.Connecter); !ok {
		t.Error("jobs/abort must implement rest.Connecter")
	}
}

func TestJobStorageUsesResourcePrefixForKeys(t *testing.T) {
	apiGroup, _, err := CreateAPIGroupInfo(
		testRESTOptions(),
		esclient.NewClientForTesting("http://unused", http.DefaultClient),
	)
	if err != nil {
		t.Fatalf("create API group info: %v", err)
	}

	store := apiGroup.VersionedResourcesStorageMap["v1"]["jobs"].(*jobstore.Lifecycle).Store
	ctx := genericapirequest.WithNamespace(genericapirequest.NewContext(), "example-project")
	if got, want := store.KeyRootFunc(ctx), "/test/example-project"; got != want {
		t.Fatalf("job key root = %q, want %q", got, want)
	}
	if got, err := store.KeyFunc(ctx, "example-job"); err != nil {
		t.Fatalf("job key: %v", err)
	} else if want := "/test/example-project/example-job"; got != want {
		t.Fatalf("job key = %q, want %q", got, want)
	}
}

func TestJobStorageSharesAttributesWithWatchCache(t *testing.T) {
	options := testRESTOptions()
	var cacheAttrs storage.AttrFunc
	options.Decorator = func(config *storagebackend.ConfigForResource, prefix string,
		keyFunc func(runtime.Object) (string, error), newFunc, newListFunc func() runtime.Object,
		attrs storage.AttrFunc, triggers storage.IndexerFuncs, indexers *cache.Indexers,
	) (storage.Interface, factory.DestroyFunc, error) {
		cacheAttrs = attrs
		return fakeStorageDecorator(config, prefix, keyFunc, newFunc, newListFunc, attrs, triggers, indexers)
	}
	shared := &generic.StoreOptions{RESTOptions: options, AttrFunc: func(runtime.Object) (labels.Set, fields.Set, error) {
		return nil, fields.Set{"source": "shared"}, nil
	}}
	s := jobstore.NewStorage()
	if err := s.CompleteWithOptions(shared); err != nil {
		t.Fatal(err)
	}
	defer s.Resource.Destroy()
	job := &ebsv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "job-a", Namespace: "project-a", Labels: map[string]string{"build": "build-a"}},
		Status:     ebsv1.JobStatus{Runner: "runner-a", Phase: ebsv1.JobPending, Stage: ebsv1.JobStagePending},
	}
	want := fields.Set{
		"metadata.name": "job-a", "metadata.namespace": "project-a",
		"metadata.deletionTimestamp": "null",
		"status.runner":              "runner-a", "status.phase": "Pending", "status.stage": "Pending",
	}
	store := s.Resource.(*genericregistry.Store)
	predicate := store.PredicateFunc(labels.SelectorFromSet(job.Labels), fields.SelectorFromSet(want))
	for _, attrs := range []storage.AttrFunc{cacheAttrs, predicate.GetAttrs} {
		if attrs == nil {
			t.Fatal("missing Job attributes")
		}
		gotLabels, gotFields, err := attrs(job)
		if err != nil || !reflect.DeepEqual(gotFields, want) || !reflect.DeepEqual(gotLabels, labels.Set(job.Labels)) {
			t.Fatalf("labels=%v fields=%v error=%v", gotLabels, gotFields, err)
		}
	}
	if matched, err := predicate.Matches(job); err != nil || !matched {
		t.Fatalf("matched=%t error=%v", matched, err)
	}
	_, sharedFields, err := shared.AttrFunc(job)
	if err != nil || sharedFields["source"] != "shared" {
		t.Fatalf("shared AttrFunc changed: fields=%v error=%v", sharedFields, err)
	}
}

func fakeStorageDecorator(
	config *storagebackend.ConfigForResource,
	resourcePrefix string,
	keyFunc func(obj runtime.Object) (string, error),
	newFunc func() runtime.Object,
	newListFunc func() runtime.Object,
	getAttrsFunc storage.AttrFunc,
	trigger storage.IndexerFuncs,
	indexers *cache.Indexers,
) (storage.Interface, factory.DestroyFunc, error) {
	return &fakeStorage{}, func() {}, nil
}

type fakeStorage struct{}

func (fakeStorage) Versioner() storage.Versioner {
	return storage.APIObjectVersioner{}
}

func (fakeStorage) Create(ctx context.Context, key string, obj, out runtime.Object, ttl uint64) error {
	return errors.New("not implemented")
}

func (fakeStorage) Delete(ctx context.Context, key string, out runtime.Object, preconditions *storage.Preconditions, validateDeletion storage.ValidateObjectFunc, cachedExistingObject runtime.Object) error {
	return errors.New("not implemented")
}

func (fakeStorage) Watch(ctx context.Context, key string, opts storage.ListOptions) (watch.Interface, error) {
	return nil, errors.New("not implemented")
}

func (fakeStorage) Get(ctx context.Context, key string, opts storage.GetOptions, objPtr runtime.Object) error {
	return errors.New("not implemented")
}

func (fakeStorage) GetList(ctx context.Context, key string, opts storage.ListOptions, listObj runtime.Object) error {
	return errors.New("not implemented")
}

func (fakeStorage) GuaranteedUpdate(ctx context.Context, key string, destination runtime.Object, ignoreNotFound bool, preconditions *storage.Preconditions, tryUpdate storage.UpdateFunc, cachedExistingObject runtime.Object) error {
	return errors.New("not implemented")
}

func (fakeStorage) Count(key string) (int64, error) {
	return 0, errors.New("not implemented")
}

func (fakeStorage) RequestWatchProgress(ctx context.Context) error {
	return errors.New("not implemented")
}
