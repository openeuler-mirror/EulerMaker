package source

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWatchFactoryRejectsUnsupportedResource(t *testing.T) {
	f := NewWatchSourceFactory(nil, 0)
	_, err := f.ForResource(BuildsGVR)
	if !errors.Is(err, ErrWatchUnsupported) {
		t.Fatalf("expected ErrWatchUnsupported, got %v", err)
	}
}

func TestPollingFactoryFreezesAfterSources(t *testing.T) {
	f := NewPollingSourceFactory(func(context.Context, schema.GroupVersionResource, metav1.ListOptions) (ListPage, error) {
		return ListPage{}, nil
	}, 10, time.Minute)
	gvr := BuildsGVR
	if _, err := f.ForResource(gvr, time.Minute, metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = f.Sources()
	if _, err := f.ForResource(gvr, time.Second, metav1.ListOptions{}); !errors.Is(err, ErrSourceStarted) {
		t.Fatalf("expected frozen factory, got %v", err)
	}
}

func TestPollingFactorySharesOnlyIdenticallyFilteredSources(t *testing.T) {
	f := NewPollingSourceFactory(func(context.Context, schema.GroupVersionResource, metav1.ListOptions) (ListPage, error) {
		return ListPage{}, nil
	}, 10, time.Minute)
	gvr := BuildsGVR
	first, err := f.ForResource(gvr, time.Minute, metav1.ListOptions{LabelSelector: "team=a", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	same, err := f.ForResource(gvr, time.Second, metav1.ListOptions{LabelSelector: "team=a", Continue: "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if first != same {
		t.Fatal("identical selectors did not share a source")
	}
	different, err := f.ForResource(gvr, time.Minute, metav1.ListOptions{LabelSelector: "team=b"})
	if err != nil {
		t.Fatal(err)
	}
	if first == different {
		t.Fatal("different selectors shared a source")
	}
	if got := first.(*PollingSource).period; got != time.Second {
		t.Fatalf("shared period = %v, want 1s", got)
	}
	if got := f.Sources(); len(got) != 2 || got[0] != first || got[1] != different {
		t.Fatalf("unexpected source order: %v", got)
	}
}
