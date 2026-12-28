package source

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type ListPage struct {
	Items                     []runtime.Object
	Continue, ResourceVersion string
}

// ListFunc transfers ownership of each page's objects to the caller.
// Subsequent calls must not reuse their backing storage.
type ListFunc func(context.Context, schema.GroupVersionResource, metav1.ListOptions) (ListPage, error)

// PollingIncludeFields returns only fields needed by polling event handlers.
// Reconcile workers fetch the fields they need with a separate GET.
func PollingIncludeFields(gvr schema.GroupVersionResource) string {
	switch gvr {
	case BuildsGVR, BuildInfosGVR, RpmReposGVR, SnapshotsGVR:
		return "metadata"
	default:
		return ""
	}
}

type pollingEntry struct {
	uid    types.UID
	object runtime.Object
}

type pollingDataError struct{ err error }

func (e *pollingDataError) Error() string { return e.err.Error() }
func (e *pollingDataError) Unwrap() error { return e.err }

type PollingSource struct {
	gvr           schema.GroupVersionResource
	name          string
	subscriptions subscriptions
	period, stale time.Duration
	pageSize      int64
	listOptions   metav1.ListOptions
	list          ListFunc
	snapshot      map[string]pollingEntry
	lastSuccess   atomic.Int64
}

func NewPollingSource(gvr schema.GroupVersionResource, period time.Duration, pageSize int64, stale time.Duration, listOptions metav1.ListOptions, list ListFunc) (*PollingSource, error) {
	if gvr.Empty() || period <= 0 || pageSize <= 0 || stale <= 0 || list == nil {
		return nil, fmt.Errorf("valid GVR, period, page size, stale threshold and list function are required")
	}
	return &PollingSource{
		gvr:         gvr,
		name:        pollingSourceName(gvr, listOptions),
		period:      period,
		stale:       max(stale, 3*period),
		pageSize:    pageSize,
		listOptions: listOptions,
		list:        list,
	}, nil
}

func (s *PollingSource) Name() string { return s.name }

func (s *PollingSource) AddEventHandler(handler ResourceEventHandler) error {
	return s.subscriptions.add(handler)
}

func (s *PollingSource) HasSynced() bool { return s.lastSuccess.Load() != 0 }

func (s *PollingSource) Ready() bool {
	last := s.lastSuccess.Load()
	return last != 0 && time.Since(time.Unix(0, last)) <= s.stale
}

func (s *PollingSource) shortenPeriod(period time.Duration) error {
	if period <= 0 {
		return fmt.Errorf("poll period must be positive")
	}
	s.subscriptions.mu.Lock()
	defer s.subscriptions.mu.Unlock()
	if s.subscriptions.started {
		return ErrSourceStarted
	}
	s.period = min(s.period, period)
	return nil
}

func (s *PollingSource) Run(ctx context.Context) error {
	handlers, err := s.subscriptions.start()
	if err != nil {
		return err
	}
	backoff := time.Second
	for {
		err = s.scan(ctx, handlers)
		if err == nil {
			backoff = time.Second
			if !waitContext(ctx, s.period) {
				return nil
			}
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		if _, fatal := err.(*pollingDataError); fatal {
			return fmt.Errorf("poll source %s: %w", s.name, err)
		}
		if !waitContext(ctx, backoff) {
			return nil
		}
		backoff = min(backoff*2, s.period)
	}
}

func (s *PollingSource) scan(ctx context.Context, handlers []ResourceEventHandler) error {
	next := make(map[string]pollingEntry, len(s.snapshot))
	continueToken := ""
	for {
		options := s.listOptions
		options.Continue = continueToken
		options.Limit = s.pageSize
		page, err := s.list(ctx, s.gvr, options)
		if err != nil {
			return err
		}
		for _, obj := range page.Items {
			if obj == nil {
				return &pollingDataError{fmt.Errorf("nil object in %s list", s.name)}
			}
			accessor, err := apiMeta.Accessor(obj)
			if err != nil {
				return &pollingDataError{err}
			}
			if accessor.GetName() == "" || accessor.GetUID() == "" || accessor.GetResourceVersion() == "" {
				return &pollingDataError{fmt.Errorf("object in %s list has incomplete metadata", s.name)}
			}
			key := accessor.GetName()
			if accessor.GetNamespace() != "" {
				key = accessor.GetNamespace() + "/" + key
			}
			if _, exists := next[key]; exists {
				return &pollingDataError{fmt.Errorf("duplicate key %s in %s list", key, s.name)}
			}
			next[key] = pollingEntry{uid: accessor.GetUID(), object: obj}
		}
		if page.Continue == "" {
			break
		}
		continueToken = page.Continue
	}
	old := s.snapshot
	s.snapshot = next
	s.dispatch(old, next, handlers)
	s.lastSuccess.Store(time.Now().UnixNano())
	return nil
}

func (s *PollingSource) dispatch(old, next map[string]pollingEntry, handlers []ResourceEventHandler) {
	for key, previous := range old {
		if _, exists := next[key]; !exists {
			s.notify(handlers, func(h ResourceEventHandler) { h.OnDelete(previous.object.DeepCopyObject()) })
		}
	}
	for key, current := range next {
		previous, exists := old[key]
		if !exists || previous.uid != current.uid {
			if exists {
				s.notify(handlers, func(h ResourceEventHandler) { h.OnDelete(previous.object.DeepCopyObject()) })
			}
			s.notify(handlers, func(h ResourceEventHandler) { h.OnAdd(current.object.DeepCopyObject()) })
			continue
		}
		s.notify(handlers, func(h ResourceEventHandler) {
			h.OnUpdate(previous.object.DeepCopyObject(), current.object.DeepCopyObject())
		})
	}
}

func (s *PollingSource) notify(handlers []ResourceEventHandler, fn func(ResourceEventHandler)) {
	for index, handler := range handlers {
		safeCall(s.name, index, func() { fn(handler) })
	}
}

func waitContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
