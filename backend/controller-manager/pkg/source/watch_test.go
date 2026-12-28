package source

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	ebsv1 "ebs-api/ebs/v1"
)

func TestWatchSourceCacheReturnsDeepCopies(t *testing.T) {
	fakeWatch := watch.NewRaceFreeFake()
	lw := &cache.ListWatch{
		ListFunc:  func(metav1.ListOptions) (runtime.Object, error) { return &ebsv1.JobList{}, nil },
		WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return fakeWatch, nil },
	}
	s, err := NewWatchSource("jobs", lw, &ebsv1.Job{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetByKey("project/job"); !errors.Is(err, ErrCacheNotSynced) {
		t.Fatalf("GetByKey before sync returned %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	waitFor(t, time.Second, s.HasSynced, "watch source did not sync")

	fakeWatch.Add(&ebsv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "project", UID: "uid", ResourceVersion: "1", Labels: map[string]string{"key": "original"}}})
	waitFor(t, time.Second, func() bool {
		_, exists, err := s.GetByKey("project/job")
		return err == nil && exists
	}, "watch event did not reach cache")

	obj, exists, err := s.GetByKey("project/job")
	if err != nil || !exists {
		t.Fatalf("GetByKey failed: exists=%t err=%v", exists, err)
	}
	obj.(*ebsv1.Job).Labels["key"] = "changed"
	again, _, err := s.GetByKey("project/job")
	if err != nil || again.(*ebsv1.Job).Labels["key"] != "original" {
		t.Fatal("GetByKey exposed the cached object by reference")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal(message)
}
