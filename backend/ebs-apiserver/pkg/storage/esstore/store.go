package esstore

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/dryrun"

	iamv1 "ebs-api/iam/v1"
	"ebs-apiserver/pkg/storage/es"
)

const (
	pitKeepAlive  = "5m"
	scanBatchSize = int64(500)
)

type sourceFilterKey struct{}
type projectionQueryKey struct{}

// WithProjectionQuery binds archive pagination to the requested projection, including fields filtered after decoding.
func WithProjectionQuery(ctx context.Context, query string) context.Context {
	return context.WithValue(ctx, projectionQueryKey{}, query)
}

// WithSourceFilter limits only the read response of ES-backed resources.
func WithSourceFilter(ctx context.Context, filter es.SourceFilter) context.Context {
	return context.WithValue(ctx, sourceFilterKey{}, filter)
}

func sourceFilter(ctx context.Context) (es.SourceFilter, bool) {
	filter, ok := ctx.Value(sourceFilterKey{}).(es.SourceFilter)
	return filter, ok
}

type Store struct {
	writeLock         sync.Locker
	deleteTransaction func(context.Context, runtime.Object, bool, func() (runtime.Object, bool, error)) (runtime.Object, bool, error)
	client            *es.Client
	resource          schema.GroupResource
	singular          schema.GroupResource
	resourceName      string
	kind              string
	namespaceScoped   bool
	newFunc           func() runtime.Object
	newListFunc       func() runtime.Object
	createStrategy    rest.RESTCreateStrategy
	updateStrategy    rest.RESTUpdateStrategy
	deleteStrategy    rest.RESTDeleteStrategy
	tableConvertor    rest.TableConvertor
	deleteHook        func(context.Context, string) error
	createHook        rest.ValidateObjectFunc
	prepareCreateHook func(context.Context, runtime.Object) error
	updateHook        rest.ValidateObjectUpdateFunc
	createTransaction func(context.Context, runtime.Object, bool, func() (runtime.Object, error)) (runtime.Object, error)
	afterWrite        func(context.Context, runtime.Object, bool)
}

type StatusStore struct {
	parent         *Store
	updateStrategy rest.RESTUpdateStrategy
}

func New(client *es.Client, resourceName, kind string, template *genericregistry.Store) *Store {
	return &Store{
		client:          client,
		resource:        template.DefaultQualifiedResource,
		singular:        template.SingularQualifiedResource,
		resourceName:    resourceName,
		kind:            kind,
		namespaceScoped: template.CreateStrategy.NamespaceScoped(),
		newFunc:         template.NewFunc,
		newListFunc:     template.NewListFunc,
		createStrategy:  template.CreateStrategy,
		updateStrategy:  template.UpdateStrategy,
		deleteStrategy:  template.DeleteStrategy,
		tableConvertor:  template.TableConvertor,
	}
}

func NewStatus(parent *Store, template *genericregistry.Store) *StatusStore {
	return &StatusStore{parent: parent, updateStrategy: template.UpdateStrategy}
}

// SetDeleteTransaction coordinates admission through the deletion-mark write.
func (s *Store) SetDeleteTransaction(hook func(context.Context, runtime.Object, bool, func() (runtime.Object, bool, error)) (runtime.Object, bool, error)) {
	s.deleteTransaction = hook
}

// SetDeleteHook registers cleanup that must succeed before an object is removed.
func (s *Store) SetDeleteHook(hook func(context.Context, string) error) { s.deleteHook = hook }

// SetCreateHook registers resource-specific validation after defaulting and before persistence.
func (s *Store) SetCreateHook(hook rest.ValidateObjectFunc) { s.createHook = hook }

// SetPrepareCreateHook fills defaults that depend on other resources before create validation hooks and persistence.
func (s *Store) SetPrepareCreateHook(hook func(context.Context, runtime.Object) error) {
	s.prepareCreateHook = hook
}

// SetWriteLock coordinates admission and persistence across related stores in this server.
func (s *Store) SetWriteLock(lock sync.Locker) { s.writeLock = lock }

// SetUpdateHook registers resource-specific validation for ordinary updates.
func (s *Store) SetUpdateHook(hook rest.ValidateObjectUpdateFunc) { s.updateHook = hook }

// SetCreateTransaction wraps persistence after all validation and admission.
// The callback must not invoke persist more than once.
func (s *Store) SetCreateTransaction(hook func(context.Context, runtime.Object, bool, func() (runtime.Object, error)) (runtime.Object, error)) {
	s.createTransaction = hook
}

// SetAfterWrite observes successful non-dry-run updates and physical deletions.
// Cleanup failures must not change an already committed operation's result.
func (s *Store) SetAfterWrite(hook func(context.Context, runtime.Object, bool)) { s.afterWrite = hook }

func (s *Store) notifyWrite(ctx context.Context, obj runtime.Object, deleted bool) {
	if s.afterWrite != nil {
		s.afterWrite(ctx, obj.DeepCopyObject(), deleted)
	}
}

func (s *Store) New() runtime.Object     { return s.newFunc() }
func (s *Store) NewList() runtime.Object { return s.newListFunc() }
func (s *Store) NamespaceScoped() bool   { return s.namespaceScoped }
func (s *Store) GetSingularName() string { return s.singular.Resource }
func (s *Store) Destroy()                {}

func (s *Store) ConvertToTable(ctx context.Context, obj runtime.Object, opts runtime.Object) (*metav1.Table, error) {
	return s.tableConvertor.ConvertToTable(ctx, obj, opts)
}

func (s *Store) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	var hit *es.Hit
	var err error
	if filter, ok := sourceFilter(ctx); ok {
		hit, err = s.client.GetWithSourceFilter(ctx, s.resourceName, s.documentID(ctx, name), filter)
	} else {
		hit, err = s.client.Get(ctx, s.resourceName, s.documentID(ctx, name))
	}
	if err != nil {
		return nil, s.apiError(err, name)
	}
	return s.objectFromHit(hit)
}

func (s *Store) Create(ctx context.Context, obj runtime.Object, admission rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	return s.CreateWithCredential(ctx, obj, nil, admission, options)
}

// CreateSnapshot persists a caller-validated snapshot without resetting its identity or business fields.
// It is create-only and is not a public REST creation entry point.
func (s *Store) CreateSnapshot(ctx context.Context, obj runtime.Object) error {
	doc, id, err := s.documentFor(ctx, obj)
	if err != nil {
		return err
	}
	_, err = s.client.Create(ctx, s.resourceName, id, doc)
	if err == nil {
		return nil
	}
	if es.IsStatus(err, 409) {
		return apierrors.NewAlreadyExists(s.resource, doc.Metadata.Name)
	}
	return s.apiError(err, doc.Metadata.Name)
}

// UpdateLifecycle applies a trusted lifecycle transition to a full object using ES CAS.
// The callback validates the transition and reports whether persistence is needed.
func (s *Store) UpdateLifecycle(ctx context.Context, name string, pre *metav1.Preconditions, dryRun bool, change func(runtime.Object) (bool, error)) (runtime.Object, error) {
	hit, err := s.client.Get(ctx, s.resourceName, s.documentID(ctx, name))
	if err != nil {
		return nil, s.apiError(err, name)
	}
	obj, err := s.objectFromHit(hit)
	if err != nil {
		return nil, err
	}
	accessor, _ := meta.Accessor(obj)
	if pre != nil && (pre.UID != nil && *pre.UID != accessor.GetUID() ||
		pre.ResourceVersion != nil && *pre.ResourceVersion != accessor.GetResourceVersion()) {
		return nil, apierrors.NewConflict(s.resource, name, fmt.Errorf("object preconditions failed"))
	}
	wasDeleting := accessor.GetDeletionTimestamp() != nil
	changed, err := change(obj)
	if err != nil {
		return nil, err
	}
	if !changed {
		return obj, nil
	}
	result, _, err := s.persistUpdate(ctx, name, hit, obj, wasDeleting, dryRun)
	return result, err
}

func (s *Store) CreateWithCredential(ctx context.Context, obj runtime.Object, credential json.RawMessage, admission rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	return s.create(ctx, obj, credential, nil, admission, options)
}

// CreateWithExternalIdentity creates a User with the UID reserved by its OAuth identity claim.
func (s *Store) CreateWithExternalIdentity(ctx context.Context, obj runtime.Object, identity *es.ExternalIdentity) (runtime.Object, error) {
	if s.resourceName != "user" || identity == nil {
		return nil, apierrors.NewBadRequest("external identity requires a User")
	}
	return s.create(ctx, obj, nil, identity, nil, &metav1.CreateOptions{})
}

func (s *Store) create(ctx context.Context, obj runtime.Object, credential json.RawMessage, identity *es.ExternalIdentity, admission rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	if options == nil {
		options = &metav1.CreateOptions{}
	}
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	reservedUID := accessor.GetUID()
	if identity != nil && reservedUID == "" {
		return nil, apierrors.NewBadRequest("OAuth User requires a reserved UID")
	}
	rest.FillObjectMetaSystemFields(accessor)
	if identity != nil {
		accessor.SetUID(reservedUID)
	}
	if accessor.GetUID() == "" {
		accessor.SetUID(types.UID(uuid.NewUUID()))
	}
	if accessor.GetGenerateName() != "" && accessor.GetName() == "" {
		accessor.SetName(s.createStrategy.GenerateName(accessor.GetGenerateName()))
	}
	if accessor.GetGeneration() == 0 {
		accessor.SetGeneration(1)
	}
	if err := rest.BeforeCreate(s.createStrategy, ctx, obj); err != nil {
		return nil, err
	}
	if s.prepareCreateHook != nil {
		if err := s.prepareCreateHook(ctx, obj); err != nil {
			return nil, err
		}
	}
	if s.writeLock != nil {
		s.writeLock.Lock()
		defer s.writeLock.Unlock()
	}
	if s.createHook != nil {
		if err := s.createHook(ctx, obj.DeepCopyObject()); err != nil {
			return nil, err
		}
	}
	if admission != nil {
		if err := admission(ctx, obj.DeepCopyObject()); err != nil {
			return nil, err
		}
	}
	doc, id, err := s.documentFor(ctx, obj)
	if err != nil {
		return nil, err
	}
	var stored any = doc
	if s.resourceName == "user" || s.resourceName == "machineaccount" {
		stored = es.IAMDocument{Document: doc, Credential: credential, ExternalIdentity: identity}
	}
	persist := func() (runtime.Object, error) {
		if dryrun.IsDryRun(options.DryRun) {
			accessor.SetResourceVersion("v1:0:0")
			return obj, nil
		}
		version, err := s.client.Create(ctx, s.resourceName, id, stored)
		if err != nil {
			if es.IsStatus(err, 409) {
				return nil, apierrors.NewAlreadyExists(s.resource, accessor.GetName())
			}
			return nil, s.apiError(err, accessor.GetName())
		}
		accessor.SetResourceVersion(encodeVersion(version.SeqNo, version.PrimaryTerm))
		return obj, nil
	}
	if s.createTransaction != nil {
		return s.createTransaction(ctx, obj.DeepCopyObject(), dryrun.IsDryRun(options.DryRun), persist)
	}
	return persist()
}

func (s *Store) Update(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, options *metav1.UpdateOptions) (runtime.Object, bool, error) {
	if s.updateHook != nil {
		admission := updateValidation
		updateValidation = func(ctx context.Context, newObj, oldObj runtime.Object) error {
			if admission != nil {
				if err := admission(ctx, newObj, oldObj); err != nil {
					return err
				}
			}
			return s.updateHook(ctx, newObj, oldObj)
		}
	}
	return s.update(ctx, name, objInfo, createValidation, updateValidation, forceAllowCreate, options, s.updateStrategy)
}

func (s *Store) update(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, options *metav1.UpdateOptions, strategy rest.RESTUpdateStrategy) (runtime.Object, bool, error) {
	if options == nil {
		options = &metav1.UpdateOptions{}
	}
	hit, err := s.client.Get(ctx, s.resourceName, s.documentID(ctx, name))
	if err != nil {
		if es.IsStatus(err, 404) && forceAllowCreate && strategy.AllowCreateOnUpdate() {
			obj, updateErr := objInfo.UpdatedObject(ctx, s.newFunc())
			if updateErr != nil {
				return nil, false, updateErr
			}
			created, createErr := s.Create(ctx, obj, createValidation, &metav1.CreateOptions{DryRun: options.DryRun})
			return created, true, createErr
		}
		return nil, false, s.apiError(err, name)
	}
	oldObj, err := s.objectFromHit(hit)
	if err != nil {
		return nil, false, err
	}
	newObj, err := objInfo.UpdatedObject(ctx, oldObj.DeepCopyObject())
	if err != nil {
		return nil, false, err
	}
	newMeta, err := meta.Accessor(newObj)
	if err != nil {
		return nil, false, apierrors.NewInternalError(err)
	}
	oldMeta, _ := meta.Accessor(oldObj)
	if pre := objInfo.Preconditions(); pre != nil && pre.UID != nil && *pre.UID != oldMeta.GetUID() {
		return nil, false, apierrors.NewConflict(s.resource, name, fmt.Errorf("UID precondition failed"))
	}
	if newMeta.GetResourceVersion() == "" && !strategy.AllowUnconditionalUpdate() {
		return nil, false, apierrors.NewConflict(s.resource, name, fmt.Errorf("metadata.resourceVersion is required"))
	}
	if newMeta.GetResourceVersion() != "" && newMeta.GetResourceVersion() != oldMeta.GetResourceVersion() {
		return nil, false, apierrors.NewConflict(s.resource, name, fmt.Errorf("resourceVersion does not match"))
	}
	oldSpec := objectField(oldObj, "spec")
	if err := rest.BeforeUpdate(strategy, ctx, newObj, oldObj); err != nil {
		return nil, false, err
	}
	if s.writeLock != nil {
		s.writeLock.Lock()
		defer s.writeLock.Unlock()
	}
	if updateValidation != nil {
		if err := updateValidation(ctx, newObj.DeepCopyObject(), oldObj.DeepCopyObject()); err != nil {
			return nil, false, err
		}
	}
	if !reflect.DeepEqual(oldSpec, objectField(newObj, "spec")) {
		newMeta.SetGeneration(oldMeta.GetGeneration() + 1)
	} else {
		newMeta.SetGeneration(oldMeta.GetGeneration())
	}
	return s.persistUpdate(ctx, name, hit, newObj, oldMeta.GetDeletionTimestamp() != nil, dryrun.IsDryRun(options.DryRun))
}

func (s *Store) persistUpdate(ctx context.Context, name string, hit *es.Hit, newObj runtime.Object, wasDeleting, dryRun bool) (runtime.Object, bool, error) {
	newMeta, _ := meta.Accessor(newObj)
	if wasDeleting && len(newMeta.GetFinalizers()) == 0 {
		if dryRun {
			return newObj, false, nil
		}
		if s.deleteHook != nil {
			if err := s.deleteHook(ctx, name); err != nil {
				return nil, false, apierrors.NewInternalError(err)
			}
		}
		if err := s.client.Delete(ctx, s.resourceName, hit.ID, hit.SeqNo, hit.PrimaryTerm); err != nil {
			return nil, false, s.apiError(err, name)
		}
		s.notifyWrite(ctx, newObj, true)
		return newObj, false, nil
	}
	if dryRun {
		return newObj, false, nil
	}
	doc, id, err := s.documentFor(ctx, newObj)
	if err != nil {
		return nil, false, err
	}
	stored, err := s.documentForUpdate(hit, doc)
	if err != nil {
		return nil, false, err
	}
	version, err := s.client.Update(ctx, s.resourceName, id, stored, hit.SeqNo, hit.PrimaryTerm)
	if err != nil {
		return nil, false, s.apiError(err, name)
	}
	newMeta.SetResourceVersion(encodeVersion(version.SeqNo, version.PrimaryTerm))
	s.notifyWrite(ctx, newObj, false)
	return newObj, false, nil
}

func (s *Store) Delete(ctx context.Context, name string, admission rest.ValidateObjectFunc, options *metav1.DeleteOptions) (runtime.Object, bool, error) {
	if options == nil {
		options = &metav1.DeleteOptions{}
	}
	hit, err := s.client.Get(ctx, s.resourceName, s.documentID(ctx, name))
	if err != nil {
		return nil, false, s.apiError(err, name)
	}
	obj, err := s.objectFromHit(hit)
	if err != nil {
		return nil, false, err
	}
	accessor, _ := meta.Accessor(obj)
	if _, _, err := rest.BeforeDelete(s.deleteStrategy, ctx, obj, options); err != nil {
		return nil, false, err
	}
	if options.Preconditions != nil {
		if options.Preconditions.UID != nil && *options.Preconditions.UID != accessor.GetUID() {
			return nil, false, apierrors.NewConflict(s.resource, name, fmt.Errorf("UID precondition failed"))
		}
		if options.Preconditions.ResourceVersion != nil && *options.Preconditions.ResourceVersion != accessor.GetResourceVersion() {
			return nil, false, apierrors.NewConflict(s.resource, name, fmt.Errorf("resourceVersion precondition failed"))
		}
	}
	if validator, ok := s.deleteStrategy.(interface {
		ValidateDelete(context.Context, runtime.Object) error
	}); ok {
		if err := validator.ValidateDelete(ctx, obj); err != nil {
			return nil, false, err
		}
	}
	if s.writeLock != nil {
		s.writeLock.Lock()
		defer s.writeLock.Unlock()
	}
	if admission != nil {
		if err := admission(ctx, obj.DeepCopyObject()); err != nil {
			return nil, false, err
		}
	}
	persist := func() (runtime.Object, bool, error) {
		if len(accessor.GetFinalizers()) > 0 {
			if accessor.GetDeletionTimestamp() == nil {
				now := metav1.Now()
				accessor.SetDeletionTimestamp(&now)
				zero := int64(0)
				accessor.SetDeletionGracePeriodSeconds(&zero)
				if !dryrun.IsDryRun(options.DryRun) {
					doc, id, docErr := s.documentFor(ctx, obj)
					if docErr != nil {
						return nil, false, docErr
					}
					stored, docErr := s.documentForUpdate(hit, doc)
					if docErr != nil {
						return nil, false, docErr
					}
					version, updateErr := s.client.Update(ctx, s.resourceName, id, stored, hit.SeqNo, hit.PrimaryTerm)
					if updateErr != nil {
						return nil, false, s.apiError(updateErr, name)
					}
					accessor.SetResourceVersion(encodeVersion(version.SeqNo, version.PrimaryTerm))
				}
			}
			return obj, false, nil
		}
		if !dryrun.IsDryRun(options.DryRun) {
			if s.deleteHook != nil {
				if err := s.deleteHook(ctx, name); err != nil {
					return nil, false, apierrors.NewInternalError(err)
				}
			}
			if err := s.client.Delete(ctx, s.resourceName, hit.ID, hit.SeqNo, hit.PrimaryTerm); err != nil {
				return nil, false, s.apiError(err, name)
			}
			s.notifyWrite(ctx, obj, true)
		}
		return obj, true, nil
	}
	if s.deleteTransaction != nil {
		return s.deleteTransaction(ctx, obj, dryrun.IsDryRun(options.DryRun), persist)
	}
	return persist()
}

func (s *Store) DeleteCollection(ctx context.Context, admission rest.ValidateObjectFunc, options *metav1.DeleteOptions, listOptions *internalversion.ListOptions) (runtime.Object, error) {
	list, err := s.List(ctx, listOptions)
	if err != nil {
		return nil, err
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	for _, item := range items {
		accessor, _ := meta.Accessor(item)
		if _, _, err := s.Delete(ctx, accessor.GetName(), admission, options); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// Exists applies the resource selectors without pagination or object decoding.
func (s *Store) Exists(ctx context.Context, options *internalversion.ListOptions) (bool, error) {
	if options == nil {
		options = &internalversion.ListOptions{}
	}
	query, err := selectorQuery(s.resourceName, s.requestNamespace(ctx), options)
	if err != nil {
		return false, apierrors.NewBadRequest(err.Error())
	}
	exists, err := s.client.Exists(ctx, s.resourceName, query)
	if err != nil {
		return false, s.apiError(err, "")
	}
	return exists, nil
}

// Count applies the resource selectors without pagination or object decoding.
func (s *Store) Count(ctx context.Context, options *internalversion.ListOptions) (int64, error) {
	if options == nil {
		options = &internalversion.ListOptions{}
	}
	query, err := selectorQuery(s.resourceName, s.requestNamespace(ctx), options)
	if err != nil {
		return 0, apierrors.NewBadRequest(err.Error())
	}
	count, err := s.client.Count(ctx, s.resourceName, query)
	if err != nil {
		return 0, s.apiError(err, "")
	}
	return count, nil
}

func (s *Store) List(ctx context.Context, options *internalversion.ListOptions) (runtime.Object, error) {
	if options == nil {
		options = &internalversion.ListOptions{}
	}
	namespace := s.requestNamespace(ctx)
	query, err := selectorQuery(s.resourceName, namespace, options)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	fingerprint := queryFingerprint(s.resourceName, namespace, options)
	if s.resourceName == "oldjob" {
		// Bind archive cursors to projection as well as resource and selectors.
		filter, _ := sourceFilter(ctx)
		encoded, _ := json.Marshal(filter)
		query, _ := ctx.Value(projectionQueryKey{}).(string)
		sum := sha256.Sum256([]byte(fingerprint + "\x00" + query + "\x00" + string(encoded)))
		fingerprint = hex.EncodeToString(sum[:])
	}
	token, err := decodeContinue(options.Continue, fingerprint)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	pitID := token.PIT
	if pitID == "" {
		pitID, err = s.client.OpenPIT(ctx, s.resourceName, pitKeepAlive)
		if err != nil {
			return nil, s.apiError(err, "")
		}
	}
	limit := options.Limit
	if limit < 0 {
		_ = s.client.ClosePIT(ctx, pitID)
		return nil, apierrors.NewBadRequest("limit must not be negative")
	}
	var hits []es.Hit
	var total int64
	searchAfter := token.SearchAfter
	for {
		size := limit
		if size == 0 {
			size = scanBatchSize
		}
		var result *es.SearchResult
		var searchErr error
		if filter, ok := sourceFilter(ctx); ok {
			result, searchErr = s.client.SearchPITWithSourceFilter(ctx, pitID, pitKeepAlive, query, size, searchAfter, filter)
		} else {
			result, searchErr = s.client.SearchPIT(ctx, pitID, pitKeepAlive, query, size, searchAfter)
		}
		if searchErr != nil {
			return nil, s.apiError(searchErr, "")
		}
		if result.PITID != "" {
			pitID = result.PITID
		}
		total = result.Total
		hits = append(hits, result.Hits...)
		if limit > 0 || int64(len(result.Hits)) < size {
			break
		}
		searchAfter = result.Hits[len(result.Hits)-1].Sort
	}
	list := s.newListFunc()
	objects := make([]runtime.Object, 0, len(hits))
	for i := range hits {
		obj, objErr := s.objectFromHit(&hits[i])
		if objErr != nil {
			return nil, objErr
		}
		objects = append(objects, obj)
	}
	if err := meta.SetList(list, objects); err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	listMeta, err := meta.ListAccessor(list)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	consumed := token.Consumed + int64(len(hits))
	if limit > 0 && consumed < total && len(hits) > 0 {
		next, tokenErr := encodeContinue(continueToken{
			Version: 1, PIT: pitID, SearchAfter: hits[len(hits)-1].Sort,
			Fingerprint: fingerprint, Consumed: consumed, ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
		})
		if tokenErr != nil {
			return nil, apierrors.NewInternalError(tokenErr)
		}
		listMeta.SetContinue(next)
		remaining := total - consumed
		listMeta.SetRemainingItemCount(&remaining)
	} else {
		_ = s.client.ClosePIT(ctx, pitID)
		remaining := int64(0)
		listMeta.SetRemainingItemCount(&remaining)
	}
	return list, nil
}

func (s *StatusStore) New() runtime.Object   { return s.parent.New() }
func (s *StatusStore) NamespaceScoped() bool { return s.parent.NamespaceScoped() }
func (s *StatusStore) Destroy()              {}
func (s *StatusStore) Get(ctx context.Context, name string, options *metav1.GetOptions) (runtime.Object, error) {
	return s.parent.Get(ctx, name, options)
}
func (s *StatusStore) Update(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, options *metav1.UpdateOptions) (runtime.Object, bool, error) {
	return s.parent.update(ctx, name, objInfo, createValidation, updateValidation, forceAllowCreate, options, s.updateStrategy)
}

func (s *Store) documentID(ctx context.Context, name string) string {
	if ns := s.requestNamespace(ctx); ns != "" {
		return ns + "/" + name
	}
	return name
}

func (s *Store) requestNamespace(ctx context.Context) string {
	if !s.namespaceScoped {
		return ""
	}
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	return ns
}

func (s *Store) documentFor(ctx context.Context, obj runtime.Object) (es.Document, string, error) {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return es.Document{}, "", apierrors.NewInternalError(err)
	}
	if s.namespaceScoped {
		expected := s.requestNamespace(ctx)
		if accessor.GetNamespace() == "" {
			accessor.SetNamespace(expected)
		}
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return es.Document{}, "", apierrors.NewInternalError(err)
	}
	labelKeys := make([]string, 0, len(accessor.GetLabels()))
	for key := range accessor.GetLabels() {
		labelKeys = append(labelKeys, key)
	}
	sort.Strings(labelKeys)
	labels := make([]es.Label, 0, len(labelKeys))
	for _, key := range labelKeys {
		labels = append(labels, es.Label{Key: key, Value: accessor.GetLabels()[key]})
	}
	id := accessor.GetName()
	if accessor.GetNamespace() != "" {
		id = accessor.GetNamespace() + "/" + id
	}
	apiVersion := "ebs/v1"
	if s.resource.Group != "" && s.resource.Group != "ebs" {
		apiVersion = s.resource.Group + "/v1"
	}
	return es.Document{
		APIVersion: apiVersion, Kind: s.kind, DocumentID: id,
		Metadata: es.Metadata{
			Name: accessor.GetName(), Namespace: accessor.GetNamespace(),
			CreationTimestamp: accessor.GetCreationTimestamp().UTC().Format(time.RFC3339Nano), Labels: labels,
		},
		Data: data,
	}, id, nil
}

func (s *Store) objectFromHit(hit *es.Hit) (runtime.Object, error) {
	var doc es.Document
	if err := hit.Decode(&doc); err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	obj := s.newFunc()
	if err := json.Unmarshal(doc.Data, obj); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("decode %s from Elasticsearch: %w", s.kind, err))
	}
	if account, ok := obj.(*iamv1.MachineAccount); ok && account.Spec.Type == "" {
		account.Spec.Type = iamv1.MachineAccountRunner
	}
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	accessor.SetResourceVersion(encodeVersion(hit.SeqNo, hit.PrimaryTerm))
	return obj, nil
}

// documentForUpdate preserves private IAM fields when public resource data changes.
func (s *Store) documentForUpdate(hit *es.Hit, doc es.Document) (any, error) {
	if s.resourceName != "user" && s.resourceName != "machineaccount" {
		return doc, nil
	}
	var stored es.IAMDocument
	if err := hit.Decode(&stored); err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	stored.Document = doc
	return stored, nil
}

func (s *Store) apiError(err error, name string) error {
	switch {
	case s.resourceName == "buildresult" && es.IsStatus(err, 404) && !es.IsDocumentNotFound(err):
		// Only a confirmed missing document can terminate an incremental Build.
		return apierrors.NewServiceUnavailable("BuildResult storage is unavailable")
	case es.IsStatus(err, 404):
		return apierrors.NewNotFound(s.resource, name)
	case es.IsStatus(err, 409):
		return apierrors.NewConflict(s.resource, name, fmt.Errorf("resourceVersion conflict"))
	case es.IsStatus(err, 400):
		return apierrors.NewBadRequest(err.Error())
	case es.IsStatus(err, 429):
		return apierrors.NewTooManyRequests(err.Error(), 0)
	default:
		return apierrors.NewServiceUnavailable(err.Error())
	}
}

func encodeVersion(seqNo, primaryTerm int64) string {
	return "v1:" + strconv.FormatInt(seqNo, 10) + ":" + strconv.FormatInt(primaryTerm, 10)
}

func objectField(obj runtime.Object, field string) interface{} {
	data, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	return data[field]
}

type continueToken struct {
	Version     int               `json:"v"`
	PIT         string            `json:"pit"`
	SearchAfter []json.RawMessage `json:"after,omitempty"`
	Fingerprint string            `json:"query"`
	Consumed    int64             `json:"consumed"`
	ExpiresAt   int64             `json:"expires"`
	Checksum    string            `json:"checksum,omitempty"`
}

func encodeContinue(token continueToken) (string, error) {
	token.Checksum = ""
	unsigned, err := json.Marshal(token)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(unsigned)
	token.Checksum = hex.EncodeToString(sum[:])
	data, err := json.Marshal(token)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func decodeContinue(value, fingerprint string) (continueToken, error) {
	if value == "" {
		return continueToken{Version: 1, Fingerprint: fingerprint}, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return continueToken{}, fmt.Errorf("invalid continue token encoding")
	}
	var token continueToken
	if err := json.Unmarshal(data, &token); err != nil {
		return continueToken{}, fmt.Errorf("invalid continue token")
	}
	checksum := token.Checksum
	token.Checksum = ""
	unsigned, _ := json.Marshal(token)
	sum := sha256.Sum256(unsigned)
	if checksum != hex.EncodeToString(sum[:]) {
		return continueToken{}, fmt.Errorf("continue token checksum mismatch")
	}
	if token.Version != 1 || token.PIT == "" || token.Fingerprint != fingerprint {
		return continueToken{}, fmt.Errorf("continue token does not match this query")
	}
	if token.ExpiresAt <= time.Now().Unix() {
		return continueToken{}, fmt.Errorf("continue token has expired")
	}
	token.Checksum = checksum
	return token, nil
}

func queryFingerprint(resource, namespace string, options *internalversion.ListOptions) string {
	var labelSelector, fieldSelector string
	if options.LabelSelector != nil {
		labelSelector = options.LabelSelector.String()
	}
	if options.FieldSelector != nil {
		fieldSelector = options.FieldSelector.String()
	}
	raw := "creation-time-desc-v1\x00" + resource + "\x00" + namespace + "\x00" + labelSelector + "\x00" + fieldSelector
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func supportsDeletionTimestampSelector(resource string) bool {
	switch resource {
	case "oldjob", "build", "buildinfo", "rpmrepo":
		return true
	default:
		return false
	}
}

func selectorQuery(resource, namespace string, options *internalversion.ListOptions) (map[string]interface{}, error) {
	must := make([]interface{}, 0)
	mustNot := make([]interface{}, 0)
	if namespace != "" {
		must = append(must, term("metadata.namespace", namespace))
	}
	if options.FieldSelector != nil {
		for _, req := range options.FieldSelector.Requirements() {
			field := req.Field
			if supportsDeletionTimestampSelector(resource) && field == "metadata.deletionTimestamp" && req.Value == "null" {
				exists := map[string]interface{}{"exists": map[string]interface{}{"field": "data.metadata.deletionTimestamp"}}
				switch req.Operator {
				case selection.Equals, selection.DoubleEquals:
					mustNot = append(mustNot, exists)
				case selection.NotEquals:
					must = append(must, exists)
				default:
					return nil, fmt.Errorf("unsupported deletionTimestamp selector")
				}
				continue
			}
			queryField, requireExists, supported := fieldSelectorMapping(resource, field)
			if !supported {
				return nil, fmt.Errorf("field selector %q is not supported", field)
			}
			if requireExists {
				must = append(must, map[string]interface{}{"exists": map[string]interface{}{"field": queryField}})
			}
			switch req.Operator {
			case selection.Equals, selection.DoubleEquals:
				must = append(must, term(queryField, req.Value))
			case selection.NotEquals:
				mustNot = append(mustNot, term(queryField, req.Value))
			default:
				return nil, fmt.Errorf("operator %q is not supported for field %q", req.Operator, field)
			}
		}
	}
	if options.LabelSelector != nil {
		reqs, selectable := options.LabelSelector.Requirements()
		if !selectable {
			must = append(must, map[string]interface{}{"match_none": map[string]interface{}{}})
		}
		for _, req := range reqs {
			key := req.Key()
			values := req.Values().List()
			var nested map[string]interface{}
			switch req.Operator() {
			case selection.Equals, selection.DoubleEquals, selection.In:
				nested = nestedLabel(key, values, true)
				must = append(must, nested)
			case selection.NotEquals, selection.NotIn:
				nested = nestedLabel(key, values, true)
				mustNot = append(mustNot, nested)
			case selection.Exists:
				must = append(must, nestedLabel(key, nil, false))
			case selection.DoesNotExist:
				mustNot = append(mustNot, nestedLabel(key, nil, false))
			default:
				return nil, fmt.Errorf("label selector operator %q is not supported", req.Operator())
			}
		}
	}
	if len(must) == 0 && len(mustNot) == 0 {
		return map[string]interface{}{"match_all": map[string]interface{}{}}, nil
	}
	boolQuery := map[string]interface{}{}
	if len(must) > 0 {
		boolQuery["filter"] = must
	}
	if len(mustNot) > 0 {
		boolQuery["must_not"] = mustNot
	}
	return map[string]interface{}{"bool": boolQuery}, nil
}

func fieldSelectorMapping(resource, field string) (queryField string, requireExists, supported bool) {
	switch field {
	case "status.runner":
		if resource == "oldjob" {
			return "data.status.runner", false, true
		}
	case "metadata.name", "metadata.namespace":
		return field, false, true
	case "status.phase":
		if supportsStatusFieldSelectors(resource) {
			return "data.status.phase", false, true
		}
	case "status.release.phase":
		if resource == "rpmrepo" {
			return "data.status.release.phase", false, true
		}
	case "status.stage":
		if supportsStatusFieldSelectors(resource) {
			return "data.status.stage", true, true
		}
	}
	return "", false, false
}

func supportsStatusFieldSelectors(resource string) bool {
	switch resource {
	case "project", "snapshot", "build", "buildinfo", "oldjob":
		return true
	default:
		return false
	}
}

func term(field, value string) map[string]interface{} {
	return map[string]interface{}{"term": map[string]string{field: value}}
}

func nestedLabel(key string, values []string, withValue bool) map[string]interface{} {
	filter := []interface{}{term("metadata.labels.key", key)}
	if withValue {
		if len(values) == 1 {
			filter = append(filter, term("metadata.labels.value", values[0]))
		} else {
			filter = append(filter, map[string]interface{}{"terms": map[string][]string{"metadata.labels.value": values}})
		}
	}
	return map[string]interface{}{"nested": map[string]interface{}{
		"path":  "metadata.labels",
		"query": map[string]interface{}{"bool": map[string]interface{}{"filter": filter}},
	}}
}

var (
	_ rest.Storage           = (*Store)(nil)
	_ rest.Getter            = (*Store)(nil)
	_ rest.Lister            = (*Store)(nil)
	_ rest.Creater           = (*Store)(nil)
	_ rest.Updater           = (*Store)(nil)
	_ rest.GracefulDeleter   = (*Store)(nil)
	_ rest.CollectionDeleter = (*Store)(nil)
	_ rest.Storage           = (*StatusStore)(nil)
	_ rest.Getter            = (*StatusStore)(nil)
	_ rest.Updater           = (*StatusStore)(nil)
)
