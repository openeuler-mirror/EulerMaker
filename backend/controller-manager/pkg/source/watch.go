package source

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
)

type WatchSource struct {
	name          string
	subscriptions subscriptions
	informer      cache.SharedInformer
}

func NewWatchSource(name string, lw cache.ListerWatcher, objectType runtime.Object, resync time.Duration) (*WatchSource, error) {
	if name == "" || lw == nil || objectType == nil {
		return nil, fmt.Errorf("name, lister-watcher and object type are required")
	}
	return &WatchSource{name: name, informer: cache.NewSharedInformer(lw, objectType, resync)}, nil
}

func (s *WatchSource) Name() string { return s.name }

func (s *WatchSource) AddEventHandler(handler ResourceEventHandler) error {
	return s.subscriptions.add(handler)
}

func (s *WatchSource) HasSynced() bool { return s.informer.HasSynced() }
func (s *WatchSource) Ready() bool     { return s.HasSynced() }

func (s *WatchSource) GetByKey(key string) (runtime.Object, bool, error) {
	if !s.HasSynced() {
		return nil, false, ErrCacheNotSynced
	}
	obj, exists, err := s.informer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	value, ok := obj.(runtime.Object)
	if !ok {
		return nil, false, fmt.Errorf("cached object %q in %s has type %T", key, s.name, obj)
	}
	return value.DeepCopyObject(), true, nil
}

func (s *WatchSource) Run(ctx context.Context) error {
	handlers, err := s.subscriptions.start()
	if err != nil {
		return err
	}
	for i, h := range handlers {
		_, err = s.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				if value, ok := obj.(runtime.Object); ok {
					safeCall(s.name, i, func() { h.OnAdd(value) })
				}
			},
			UpdateFunc: func(oldObj, newObj any) {
				oldValue, okOld := oldObj.(runtime.Object)
				newValue, okNew := newObj.(runtime.Object)
				if okOld && okNew {
					safeCall(s.name, i, func() { h.OnUpdate(oldValue, newValue) })
				}
			},
			DeleteFunc: func(obj any) {
				value, ok := watchDeletedObject(obj)
				if ok {
					safeCall(s.name, i, func() { h.OnDelete(value) })
				}
			},
		})
		if err != nil {
			return fmt.Errorf("register handler on %s: %w", s.name, err)
		}
	}
	s.informer.Run(ctx.Done())
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("watch source %s stopped unexpectedly", s.name)
}

func watchDeletedObject(obj any) (runtime.Object, bool) {
	if value, ok := obj.(runtime.Object); ok {
		return value, true
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		value, valid := tombstone.Obj.(runtime.Object)
		return value, valid
	}
	return nil, false
}
