package snapshot

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/source"
)

type buildReader struct {
	clientpkg.Interface
	t        *testing.T
	response runtime.Object
}

func (r *buildReader) GetWithFields(_ context.Context, gvr schema.GroupVersionResource, namespace, name, fields string) (runtime.Object, error) {
	if gvr != source.BuildsGVR || namespace != "project-a" || name != "build-a" || fields != "metadata,spec.buildType,spec.packages" {
		r.t.Fatalf("unexpected parent query: %v %s/%s fields=%q", gvr, namespace, name, fields)
	}
	return r.response, nil
}

func TestGetBuildProjection(t *testing.T) {
	snapshot, build := baseObjects(nil)
	reader := &buildReader{t: t, response: build}
	client := newAPIClient(reader)
	if got, err := client.GetBuild(context.Background(), build.Namespace, build.Name); err != nil || got != build {
		t.Fatalf("parent=%v err=%v", got, err)
	}
	reader.response = snapshot
	if _, err := client.GetBuild(context.Background(), build.Namespace, build.Name); err == nil {
		t.Fatal("accepted a non-Build response")
	}
}
