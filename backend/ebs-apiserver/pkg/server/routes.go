package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/emicklei/go-restful/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"

	ebsv1 "ebs-api/ebs/v1"
	jobstore "ebs-apiserver/pkg/registry/ebs/job"
)

var projectScopedResources = map[string]struct{}{
	"snapshots":    {},
	"builds":       {},
	"buildinfos":   {},
	"buildgraphs":  {},
	"buildresults": {},
	"rpmrepos":     {},
	"jobs":         {},
	"oldjobs":      {},
}

// Named GET handlers do not decode ListOptions, so reject watch/version options before routing.
func withImmutableReadOptions(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := genericapirequest.RequestInfoFrom(r.Context())
		if !ok || info.APIGroup != "ebs" {
			next.ServeHTTP(w, r)
			return
		}
		resource := info.Resource
		if resource == "projects" {
			resource = info.Subresource
		}
		if resource == "oldjobs" || resource == "buildresults" {
			for key, values := range r.URL.Query() {
				for _, value := range values {
					invalid := (key == "resourceVersion" || key == "resourceVersionMatch") && value != ""
					invalid = invalid || key == "watch" && value != "" && value != "false" && value != "0"
					if invalid {
						responsewriters.ErrorNegotiated(apierrors.NewBadRequest(fmt.Sprintf("%s does not support %s", resource, key)), Codecs, ebsv1.SchemeGroupVersion, w, r)
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func installProjectAliasRoutes(srv *genericapiserver.GenericAPIServer) {
	var ws *restful.WebService
	for _, existing := range srv.Handler.GoRestfulContainer.RegisteredWebServices() {
		if existing.RootPath() == "/apis/ebs/v1" {
			ws = existing
			break
		}
	}
	if ws == nil {
		return
	}

	handler := func(req *restful.Request, resp *restful.Response) {
		project := req.PathParameter("project")
		remainder := strings.Trim(req.PathParameter("remainder"), "/")
		parts := strings.Split(remainder, "/")
		if project == "" || len(parts) == 0 {
			http.NotFound(resp.ResponseWriter, req.Request)
			return
		}
		if _, ok := projectScopedResources[parts[0]]; !ok {
			http.NotFound(resp.ResponseWriter, req.Request)
			return
		}

		ctx := genericapirequest.WithNamespace(req.Request.Context(), project)
		if remainder == "jobs" && req.Request.Method == http.MethodGet {
			query := req.Request.URL.Query()
			if order, ok := query["sortBy"]; ok {
				watch := query.Get("watch")
				if len(order) != 1 || order[0] != "-status.startTime" || (watch != "" && watch != "0" && !strings.EqualFold(watch, "false")) {
					responsewriters.ErrorNegotiated(apierrors.NewBadRequest("sortBy only supports -status.startTime on non-watch Job lists"), Codecs, ebsv1.SchemeGroupVersion, resp.ResponseWriter, req.Request)
					return
				}
				query.Del("continue")
				ctx = jobstore.WithStartTimeOrder(ctx, project, query.Encode())
			}
		}
		rewritten := req.Request.Clone(ctx)
		rewritten.URL = cloneURL(req.Request.URL)
		rewritten.URL.Path = "/apis/ebs/v1/namespaces/" + url.PathEscape(project) + "/" + remainder
		rewritten.URL.RawPath = ""
		rewritten.RequestURI = ""

		srv.Handler.ServeHTTP(resp.ResponseWriter, rewritten)
	}

	for _, method := range []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
	} {
		ws.Route(ws.Method(method).Path("/projects/{project}/{remainder:*}").To(handler))
	}
}

func cloneURL(in *url.URL) *url.URL {
	if in == nil {
		return &url.URL{}
	}
	out := *in
	return &out
}

var runnerJobQueryParameters = map[string]struct{}{
	"watch":               {},
	"resourceVersion":     {},
	"timeoutSeconds":      {},
	"allowWatchBookmarks": {},
	"includeFields":       {},
	"excludeFields":       {},
}

func runnerJobLongRunningCheck(base genericapirequest.LongRunningRequestCheck) genericapirequest.LongRunningRequestCheck {
	return func(req *http.Request, info *genericapirequest.RequestInfo) bool {
		if base != nil && base(req, info) {
			return true
		}
		if req.Method != http.MethodGet {
			return false
		}
		parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
		if len(parts) != 6 || parts[0] != "apis" || parts[1] != "ebs" || parts[2] != "v1" || parts[3] != "runners" || parts[5] != "jobs" {
			return false
		}
		watch := strings.ToLower(req.URL.Query().Get("watch"))
		return watch != "" && watch != "false" && watch != "0"
	}
}

func installRunnerJobAliasRoutes(srv *genericapiserver.GenericAPIServer) {
	var ws *restful.WebService
	for _, existing := range srv.Handler.GoRestfulContainer.RegisteredWebServices() {
		if existing.RootPath() == "/apis/ebs/v1" {
			ws = existing
			break
		}
	}
	if ws == nil {
		return
	}

	ws.Route(ws.GET("/runners/{runner}/jobs").To(func(req *restful.Request, resp *restful.Response) {
		runner := req.PathParameter("runner")
		if len(utilvalidation.IsDNS1123Label(runner)) != 0 {
			http.Error(resp.ResponseWriter, "invalid runner name", http.StatusBadRequest)
			return
		}
		query := req.Request.URL.Query()
		for key := range query {
			if _, ok := runnerJobQueryParameters[key]; !ok {
				http.Error(resp.ResponseWriter, "unsupported query parameter", http.StatusBadRequest)
				return
			}
		}
		query.Set("fieldSelector", "status.runner="+runner)
		rewritten := req.Request.Clone(req.Request.Context())
		rewritten.URL = cloneURL(req.Request.URL)
		rewritten.URL.Path = "/apis/ebs/v1/jobs"
		rewritten.URL.RawPath = ""
		rewritten.URL.RawQuery = query.Encode()
		rewritten.RequestURI = ""
		rewritten = rewritten.WithContext(globalJobRequestContext(rewritten.Context(), rewritten.URL.Path))
		srv.Handler.ServeHTTP(resp.ResponseWriter, rewritten)
	}))
}

func globalJobRequestContext(ctx context.Context, path string) context.Context {
	info, ok := genericapirequest.RequestInfoFrom(ctx)
	if !ok || info == nil {
		return ctx
	}
	global := *info
	global.Path = path
	global.Resource = "jobs"
	global.Name = ""
	global.Subresource = ""
	return genericapirequest.WithRequestInfo(ctx, &global)
}
