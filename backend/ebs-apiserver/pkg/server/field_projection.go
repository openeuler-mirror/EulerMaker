package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"ebs-apiserver/pkg/storage/es"
	"ebs-apiserver/pkg/storage/esstore"
)

// Field paths are relative to one resource, including for list responses.
// Projection changes only the response; the stored object remains complete.
type fieldProjection struct {
	include *fieldPathNode
	exclude *fieldPathNode
}

type fieldPathNode struct {
	terminal bool
	children map[string]*fieldPathNode
}

type projectionBypassKey struct{}

var projectableResourceKinds = map[string]struct{}{
	"Config":         {},
	"Script":         {},
	"Project":        {},
	"Snapshot":       {},
	"Build":          {},
	"BuildInfo":      {},
	"BuildGraph":     {},
	"BuildResult":    {},
	"RpmRepo":        {},
	"Job":            {},
	"Runner":         {},
	"User":           {},
	"MachineAccount": {},
}

func parseFieldProjection(r *http.Request) (fieldProjection, bool, error) {
	query := r.URL.Query()
	include, hasInclude := query["includeFields"]
	exclude, hasExclude := query["excludeFields"]
	if !hasInclude && !hasExclude {
		return fieldProjection{}, false, nil
	}
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/apis/") {
		return fieldProjection{}, true, fmt.Errorf("field projection is supported only for resource GET and LIST")
	}
	if watch := query.Get("watch"); watch != "" && !strings.EqualFold(watch, "false") && watch != "0" {
		return fieldProjection{}, true, fmt.Errorf("field projection is not supported for watch")
	}
	if accept := r.Header.Get("Accept"); accept != "" && accept != "*/*" && !strings.Contains(accept, "application/json") {
		return fieldProjection{}, true, fmt.Errorf("field projection requires a JSON response")
	}
	includeTree, err := parseFieldPaths(include)
	if err != nil {
		return fieldProjection{}, true, fmt.Errorf("invalid includeFields: %w", err)
	}
	excludeTree, err := parseFieldPaths(exclude)
	if err != nil {
		return fieldProjection{}, true, fmt.Errorf("invalid excludeFields: %w", err)
	}
	return fieldProjection{include: includeTree, exclude: excludeTree}, true, nil
}

func parseFieldPaths(values []string) (*fieldPathNode, error) {
	if len(values) == 0 {
		return nil, nil
	}
	root := &fieldPathNode{children: make(map[string]*fieldPathNode)}
	count := 0
	for _, value := range values {
		for _, path := range strings.Split(value, ",") {
			path = strings.TrimSpace(path)
			if path == "" || len(path) > 256 {
				return nil, fmt.Errorf("field paths must be non-empty and at most 256 characters")
			}
			count++
			if count > 64 {
				return nil, fmt.Errorf("at most 64 field paths are allowed")
			}
			node := root
			for _, part := range strings.Split(path, ".") {
				if part == "" || strings.TrimSpace(part) != part {
					return nil, fmt.Errorf("invalid field path %q", path)
				}
				if node.children[part] == nil {
					node.children[part] = &fieldPathNode{children: make(map[string]*fieldPathNode)}
				}
				node = node.children[part]
			}
			node.terminal = true
		}
	}
	return root, nil
}

func withFieldProjection(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(projectionBypassKey{}) != nil {
			next.ServeHTTP(w, r)
			return
		}
		projection, requested, err := parseFieldProjection(r)
		if err != nil {
			writeFieldProjectionError(w, err)
			return
		}
		if !requested {
			next.ServeHTTP(w, r)
			return
		}
		buffer := httptest.NewRecorder()
		ctx := context.WithValue(r.Context(), projectionBypassKey{}, true)
		if strings.HasPrefix(r.URL.Path, "/apis/ebs/v1/") {
			query := r.URL.Query()
			ctx = esstore.WithProjectionQuery(ctx, (url.Values{"includeFields": query["includeFields"], "excludeFields": query["excludeFields"]}).Encode())
			if filter, ok := projection.sourceFilter(); ok {
				ctx = esstore.WithSourceFilter(ctx, filter)
			}
		}
		innerRequest := r.Clone(ctx)
		// The body is decoded as JSON below. Let an outer HTTP middleware
		// negotiate compression after projection instead of compressing this
		// intermediate response.
		innerRequest.Header.Del("Accept-Encoding")
		next.ServeHTTP(buffer, innerRequest)
		result := buffer.Result()
		defer result.Body.Close()
		if result.StatusCode < 200 || result.StatusCode >= 300 {
			copyProjectedResponse(w, result.Header, result.StatusCode, buffer.Body.Bytes())
			return
		}
		if !strings.Contains(result.Header.Get("Content-Type"), "application/json") {
			writeFieldProjectionError(w, fmt.Errorf("field projection requires a JSON resource response"))
			return
		}
		upstreamBody := buffer.Body.Bytes()
		switch strings.ToLower(strings.TrimSpace(result.Header.Get("Content-Encoding"))) {
		case "", "identity":
		case "gzip":
			reader, gzipErr := gzip.NewReader(bytes.NewReader(upstreamBody))
			if gzipErr != nil {
				writeFieldProjectionError(w, fmt.Errorf("decode compressed resource response: %w", gzipErr))
				return
			}
			upstreamBody, err = io.ReadAll(reader)
			closeErr := reader.Close()
			if err != nil || closeErr != nil {
				writeFieldProjectionError(w, fmt.Errorf("decode compressed resource response: read=%v, close=%v", err, closeErr))
				return
			}
		default:
			writeFieldProjectionError(w, fmt.Errorf("unsupported resource response encoding %q", result.Header.Get("Content-Encoding")))
			return
		}
		body, err := projection.apply(upstreamBody)
		if err != nil {
			writeFieldProjectionError(w, err)
			return
		}
		headers := result.Header.Clone()
		headers.Del("Content-Encoding")
		copyProjectedResponse(w, headers, result.StatusCode, body)
	})
}

// Read packageRepos as a whole even for nested selections. ES may drop array
// elements with missing fields, but the response must preserve their positions.
func includeSourceFields(filter *es.SourceFilter, path string, node *fieldPathNode) bool {
	if node.terminal || path == "spec.packageRepos" {
		switch path {
		case "apiVersion", "kind", "metadata", "metadata.name", "metadata.namespace", "metadata.uid",
			"metadata.resourceVersion", "metadata.labels", "metadata.annotations", "metadata.deletionTimestamp":
			// Always read type and full metadata, then trim them in the response.
			return true
		case "spec", "spec.buildType", "spec.arch", "spec.publish", "spec.packages", "spec.payload",
			"spec.distro", "spec.buildArches", "spec.defaultRef", "spec.packageURLTemplate",
			"spec.packageRepos", "spec.bootstrapRepos", "spec.buildPayload",
			"status", "status.phase", "status.stage", "status.endTime", "status.specResults", "status.conditions",
			"status.baseBuildRef", "status.packageRepoStatuses", "status.result",
			"status.repository.repositoryUID", "status.repository.contentURL", "status.repository.transition",
			"status.repository.sourceJobNames", "status.repository.skippedJobNames",
			"status.release.phase", "status.release.transition":
			filter.Includes = append(filter.Includes, "data."+path)
			return true
		}
		return false
	}
	for name, child := range node.children {
		if !includeSourceFields(filter, path+"."+name, child) {
			return false
		}
	}
	return true
}

func (p fieldProjection) sourceFilter() (es.SourceFilter, bool) {
	filter := es.SourceFilter{}
	if p.include != nil {
		filter.Includes = []string{"data.apiVersion", "data.kind", "data.metadata"}
		for field, node := range p.include.children {
			if !includeSourceFields(&filter, field, node) {
				return es.SourceFilter{}, false
			}
		}
	}
	if p.exclude != nil {
		for field, node := range p.exclude.children {
			if field == "spec" && node.terminal {
				filter.Excludes = append(filter.Excludes, "data.spec")
			} else if field == "status" {
				if results := node.children["specResults"]; results != nil && results.terminal {
					filter.Excludes = append(filter.Excludes, "data.status.specResults")
				}
			}
		}
	}
	sort.Strings(filter.Includes)
	sort.Strings(filter.Excludes)
	return filter, len(filter.Includes) != 0 || len(filter.Excludes) != 0
}

func (p fieldProjection) apply(body []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var object map[string]interface{}
	if err := decoder.Decode(&object); err != nil {
		return nil, fmt.Errorf("decode resource response: %w", err)
	}
	kind, _ := object["kind"].(string)
	resourceKind := strings.TrimSuffix(kind, "List")
	if _, ok := projectableResourceKinds[resourceKind]; !ok {
		return nil, fmt.Errorf("field projection is supported only for resource GET and LIST")
	}
	if items, isList := object["items"]; isList {
		values, ok := items.([]interface{})
		if !strings.HasSuffix(kind, "List") || (!ok && items != nil) {
			return nil, fmt.Errorf("invalid resource list response")
		}
		if ok {
			for i, item := range values {
				values[i] = p.applyItem(item)
			}
			object["items"] = values
		}
	} else {
		apiVersion := object["apiVersion"]
		projected := p.applyItem(object)
		object, _ = projected.(map[string]interface{})
		if object == nil {
			object = make(map[string]interface{})
		}
		object["kind"] = kind
		if apiVersion != nil {
			object["apiVersion"] = apiVersion
		}
	}
	return json.Marshal(object)
}

func (p fieldProjection) applyItem(value interface{}) interface{} {
	object, _ := value.(map[string]interface{})
	var apiVersion, kind interface{}
	if object != nil {
		apiVersion, kind = object["apiVersion"], object["kind"]
	}
	if p.include != nil {
		value, _ = includeFieldPaths(value, p.include)
	}
	if p.exclude != nil {
		excludeFieldPaths(value, p.exclude)
	}
	if value == nil {
		value = map[string]interface{}{}
	}
	if object, ok := value.(map[string]interface{}); ok {
		if apiVersion != nil {
			object["apiVersion"] = apiVersion
		}
		if kind != nil {
			object["kind"] = kind
		}
	}
	return value
}

func includeFieldPaths(value interface{}, node *fieldPathNode) (interface{}, bool) {
	if node.terminal {
		return value, true
	}
	switch object := value.(type) {
	case map[string]interface{}:
		selected := make(map[string]interface{})
		for key, child := range node.children {
			if field, exists := object[key]; exists {
				if projected, ok := includeFieldPaths(field, child); ok {
					selected[key] = projected
				}
			}
		}
		return selected, len(selected) > 0
	case []interface{}:
		selected := make([]interface{}, len(object))
		for i, item := range object {
			projected, ok := includeFieldPaths(item, node)
			if ok {
				selected[i] = projected
			} else {
				selected[i] = map[string]interface{}{}
			}
		}
		return selected, true
	default:
		return nil, false
	}
}

func excludeFieldPaths(value interface{}, node *fieldPathNode) {
	switch object := value.(type) {
	case map[string]interface{}:
		for key, child := range node.children {
			if child.terminal {
				delete(object, key)
			} else {
				excludeFieldPaths(object[key], child)
			}
		}
	case []interface{}:
		for _, item := range object {
			excludeFieldPaths(item, node)
		}
	}
}

func copyProjectedResponse(w http.ResponseWriter, headers http.Header, status int, body []byte) {
	for key, values := range headers {
		w.Header()[key] = append([]string(nil), values...)
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeFieldProjectionError(w http.ResponseWriter, err error) {
	status := apierrors.NewBadRequest(err.Error()).ErrStatus
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(status)
}
