package source

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func object(name, uid, rv string) runtime.Object {
	return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), ResourceVersion: rv}}
}

func TestPollingSourceScanAndFailedPageKeepsSnapshot(t *testing.T) {
	gvr := BuildsGVR
	pages := map[string]ListPage{
		"":     {Items: []runtime.Object{object("a", "1", "1")}, Continue: "next"},
		"next": {Items: []runtime.Object{object("b", "2", "1")}},
	}
	list := func(_ context.Context, _ schema.GroupVersionResource, options metav1.ListOptions) (ListPage, error) {
		page, ok := pages[options.Continue]
		if !ok {
			return ListPage{}, errors.New("page failed")
		}
		return page, nil
	}
	s, err := NewPollingSource(gvr, time.Second, 10, time.Second, metav1.ListOptions{}, list)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	h := ResourceEventHandlerFuncs{
		AddFunc: func(obj runtime.Object) { events = append(events, "add:"+obj.(metav1.Object).GetName()) },
		UpdateFunc: func(old, obj runtime.Object) {
			events = append(events, "update:"+obj.(metav1.Object).GetName()+":"+old.(metav1.Object).GetResourceVersion())
		},
		DeleteFunc: func(obj runtime.Object) { events = append(events, "delete:"+obj.(metav1.Object).GetName()) },
	}
	if err := s.AddEventHandler(h); err != nil {
		t.Fatal(err)
	}
	handlers, err := s.subscriptions.start()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background(), handlers); err != nil {
		t.Fatal(err)
	}
	if len(s.snapshot) != 2 || !s.HasSynced() || !s.Ready() {
		t.Fatalf("unexpected initial state: items=%d synced=%v ready=%v", len(s.snapshot), s.HasSynced(), s.Ready())
	}
	events = nil
	last := s.lastSuccess.Load()
	pages[""] = ListPage{Items: []runtime.Object{object("a", "1", "2")}, Continue: "broken"}
	if err := s.scan(context.Background(), handlers); err == nil {
		t.Fatal("expected page failure")
	}
	if len(events) != 0 || s.lastSuccess.Load() != last {
		t.Fatalf("failed scan published partial results: %v", events)
	}

	// A stale source stays synced. Recovery must compare with the last complete scan.
	s.lastSuccess.Store(time.Now().Add(-time.Hour).UnixNano())
	if !s.HasSynced() || s.Ready() {
		t.Fatal("stale source should be synced but not ready")
	}
	pages[""] = ListPage{Items: []runtime.Object{object("a", "1", "1")}}
	if err := s.scan(context.Background(), handlers); err != nil {
		t.Fatal(err)
	}
	if !s.Ready() || !slices.Equal(events, []string{"delete:b", "update:a:1"}) {
		t.Fatalf("unexpected recovery: ready=%v events=%v", s.Ready(), events)
	}
	events = nil
	pages[""] = ListPage{Items: []runtime.Object{object("a", "3", "1")}}
	if err := s.scan(context.Background(), handlers); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(events, []string{"delete:a", "add:a"}) {
		t.Fatalf("unexpected UID replacement: %v", events)
	}
}

func TestPollingSourceIsolatesSubscribersAndSnapshot(t *testing.T) {
	list := func(context.Context, schema.GroupVersionResource, metav1.ListOptions) (ListPage, error) {
		item := object("a", "1", "1")
		item.(metav1.Object).SetLabels(map[string]string{"key": "original"})
		return ListPage{Items: []runtime.Object{item}}, nil
	}
	s, err := NewPollingSource(BuildsGVR, time.Second, 10, time.Minute, metav1.ListOptions{}, list)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(obj runtime.Object) { obj.(metav1.Object).GetLabels()["key"] = "changed" }
	var values []string
	record := func(obj runtime.Object) { values = append(values, obj.(metav1.Object).GetLabels()["key"]) }
	handlers := []ResourceEventHandler{
		ResourceEventHandlerFuncs{AddFunc: mutate, UpdateFunc: func(old, next runtime.Object) { mutate(old); mutate(next) }},
		ResourceEventHandlerFuncs{AddFunc: record, UpdateFunc: func(old, next runtime.Object) { record(old); record(next) }},
	}
	for range 2 {
		if err := s.scan(context.Background(), handlers); err != nil {
			t.Fatal(err)
		}
	}
	record(s.snapshot["a"].object)
	if !slices.Equal(values, []string{"original", "original", "original", "original"}) {
		t.Fatalf("handler mutation leaked into another event or the snapshot: %v", values)
	}
}

func TestPollingSourceRejectsInvalidSnapshot(t *testing.T) {
	for _, items := range [][]runtime.Object{
		{object("a", "1", "")},
		{object("a", "1", "1"), object("a", "2", "2")},
	} {
		list := func(context.Context, schema.GroupVersionResource, metav1.ListOptions) (ListPage, error) {
			return ListPage{Items: items}, nil
		}
		s, err := NewPollingSource(BuildsGVR, time.Second, 10, time.Minute, metav1.ListOptions{}, list)
		if err != nil {
			t.Fatal(err)
		}
		var invalid *pollingDataError
		if err := s.scan(context.Background(), nil); !errors.As(err, &invalid) || s.HasSynced() || s.Ready() {
			t.Fatalf("invalid scan: err=%v synced=%v ready=%v", err, s.HasSynced(), s.Ready())
		}
	}
}

func TestPollingSourceRegistrationFreezesAtRun(t *testing.T) {
	s, err := NewPollingSource(BuildsGVR, time.Hour, 10, time.Hour, metav1.ListOptions{}, func(context.Context, schema.GroupVersionResource, metav1.ListOptions) (ListPage, error) {
		return ListPage{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.shortenPeriod(time.Second), ErrSourceStarted) {
		t.Fatal("changing period after Run must fail")
	}
	if !errors.Is(s.AddEventHandler(ResourceEventHandlerFuncs{}), ErrSourceStarted) {
		t.Fatal("registration after Run must fail")
	}
	if !errors.Is(s.Run(ctx), ErrSourceStarted) {
		t.Fatal("second Run must fail")
	}
}

func TestPollingSourcePassesSelectorsToEveryPage(t *testing.T) {
	gvr := BuildsGVR
	want := metav1.ListOptions{LabelSelector: "build.ebs.io/os=openEuler", FieldSelector: "status.phase=Pending"}
	var calls []metav1.ListOptions
	list := func(_ context.Context, _ schema.GroupVersionResource, options metav1.ListOptions) (ListPage, error) {
		calls = append(calls, options)
		if options.Continue == "" {
			return ListPage{Continue: "next"}, nil
		}
		return ListPage{}, nil
	}
	s, err := NewPollingSource(gvr, time.Second, 25, time.Minute, want, list)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.scan(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !s.HasSynced() || !s.Ready() {
		t.Fatal("empty list should complete initial sync")
	}
	if len(calls) != 2 {
		t.Fatalf("got %d List calls, want 2", len(calls))
	}
	for i, options := range calls {
		if options.LabelSelector != want.LabelSelector || options.FieldSelector != want.FieldSelector || options.Limit != 25 {
			t.Fatalf("call %d options = %#v", i, options)
		}
	}
	if calls[0].Continue != "" || calls[1].Continue != "next" {
		t.Fatalf("unexpected continue tokens: %#v", calls)
	}
}

func TestPollingIncludeFields(t *testing.T) {
	tests := []struct {
		gvr  schema.GroupVersionResource
		want string
	}{
		{BuildsGVR, "metadata"},
		{RpmReposGVR, "metadata"},
		{SnapshotsGVR, "metadata"},
		{BuildInfosGVR, "metadata"},
		{ProjectsGVR, ""},
		{JobsGVR, ""},
	}
	for _, tt := range tests {
		if got := PollingIncludeFields(tt.gvr); got != tt.want {
			t.Errorf("PollingIncludeFields(%s) = %q, want %q", tt.gvr, got, tt.want)
		}
	}
}
