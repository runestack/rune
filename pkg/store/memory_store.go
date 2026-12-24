package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/runestack/rune/pkg/types"
)

// MemoryStore is a simple in-memory implementation of the Store interface for testing.
type MemoryStore struct {
	data     map[types.ResourceType]map[string]map[string]interface{}
	mutex    sync.RWMutex
	kekBytes []byte
}

// NewMemoryStore creates a new in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		data: make(map[types.ResourceType]map[string]map[string]interface{}),
	}
}

// Open initializes the memory store.
func (m *MemoryStore) Open(dbPath string) error {
	// No-op for memory store
	return nil
}

// Close closes the memory store.
func (m *MemoryStore) Close() error {
	// No-op for memory store
	return nil
}

// GetOpts returns zero-value options for memory store (plus any KEK set).
func (m *MemoryStore) GetOpts() StoreOptions { return StoreOptions{KEKBytes: m.kekBytes} }

// SetKEKBytes records the master key handed to SecretRepos built from this store.
func (m *MemoryStore) SetKEKBytes(key []byte) { m.kekBytes = append([]byte(nil), key...) }

// Get retrieves an object from the memory store.
func (m *MemoryStore) Get(ctx context.Context, resourceType types.ResourceType, namespace, name string, value interface{}) error {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	nsMap, ok := m.data[resourceType]
	if !ok {
		return fmt.Errorf("resource type %w: %s", ErrNotFound, resourceType)
	}

	objMap, ok := nsMap[namespace]
	if !ok {
		return fmt.Errorf("namespace %w: %s", ErrNotFound, namespace)
	}

	obj, ok := objMap[name]
	if !ok {
		return fmt.Errorf("object %w: %s", ErrNotFound, name)
	}

	// Convert the stored object to the target type using JSON marshaling/unmarshaling
	// This is a bit inefficient but ensures type conversion works correctly
	jsonData, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("failed to marshal stored object: %w", err)
	}

	err = json.Unmarshal(jsonData, value)
	if err != nil {
		return fmt.Errorf("failed to unmarshal into target type: %w", err)
	}

	return nil
}

// GetInstance retrieves an instance by ID.
func (m *MemoryStore) GetInstanceByID(ctx context.Context, namespace, instanceID string) (*types.Instance, error) {
	var instance types.Instance
	err := m.Get(ctx, types.ResourceTypeInstance, namespace, instanceID, &instance)
	if err != nil {
		return nil, err
	}
	return &instance, nil
}

// List lists objects from the memory store.
func (m *MemoryStore) List(ctx context.Context, resourceType types.ResourceType, namespace string, value interface{}) error {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	nsMap, ok := m.data[resourceType]
	if !ok {
		return nil
	}

	objMap, ok := nsMap[namespace]
	if !ok {
		return nil
	}

	result := make([]interface{}, 0, len(objMap))
	for _, obj := range objMap {
		result = append(result, obj)
	}

	return UnmarshalResource(result, value)
}

func (m *MemoryStore) ListAll(ctx context.Context, resourceType types.ResourceType, value interface{}) error {
	return m.List(ctx, resourceType, "", value)
}

// Create creates an object in the memory store.
func (m *MemoryStore) Create(ctx context.Context, resourceType types.ResourceType, namespace, name string, value interface{}) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	nsMap, ok := m.data[resourceType]
	if !ok {
		nsMap = make(map[string]map[string]interface{})
		m.data[resourceType] = nsMap
	}

	objMap, ok := nsMap[namespace]
	if !ok {
		objMap = make(map[string]interface{})
		nsMap[namespace] = objMap
	}

	_, exists := objMap[name]
	if exists {
		return fmt.Errorf("object already exists: %s", name)
	}

	// For specific types, make sure we store a copy to prevent modification
	switch v := value.(type) {
	case *types.Service:
		// Create a copy to store
		obj := *v
		objMap[name] = obj
	default:
		objMap[name] = value
	}

	return nil
}

func (m *MemoryStore) CreateResource(ctx context.Context, resourceType types.ResourceType, resource interface{}) error {
	// Special case for Namespace resources
	if resourceType == types.ResourceTypeNamespace {
		namespace, ok := resource.(*types.Namespace)
		if !ok {
			return fmt.Errorf("expected Namespace type for namespace resource")
		}

		// Use the namespace name as both namespace and name
		// This effectively stores namespaces in a pseudo-namespace called "system"
		return m.Create(ctx, resourceType, "system", namespace.Name, namespace)
	}

	// Normal handling for other resource types
	namespacedResource, ok := resource.(types.NamespacedResource)
	if !ok {
		return fmt.Errorf("resource must implement NamespacedResource interface")
	}

	nn := namespacedResource.NamespacedName()
	return m.Create(ctx, resourceType, nn.Namespace, nn.Name, resource)
}

// Update updates an object in the memory store.
func (m *MemoryStore) Update(ctx context.Context, resourceType types.ResourceType, namespace, name string, value interface{}, opts ...UpdateOption) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	// Parse update options but we don't use them in memory store
	_ = ParseUpdateOptions(opts...)

	nsMap, ok := m.data[resourceType]
	if !ok {
		return fmt.Errorf("resource type %w: %s", ErrNotFound, resourceType)
	}

	objMap, ok := nsMap[namespace]
	if !ok {
		return fmt.Errorf("namespace %w: %s", ErrNotFound, namespace)
	}

	_, exists := objMap[name]
	if !exists {
		return fmt.Errorf("object %w: %s", ErrNotFound, name)
	}

	// Increment generation for service resources
	if resourceType == types.ResourceTypeService {
		if service, ok := value.(*types.Service); ok {
			// Increment the generation counter
			service.Metadata.Generation++
		}
	}

	// For specific types, make sure we store a copy to prevent modification
	switch v := value.(type) {
	case *types.Service:
		// Create a copy to store
		obj := *v
		objMap[name] = obj
	default:
		objMap[name] = value
	}

	return nil
}

// UpdateFunc runs read → mutate → write under the store's write lock, so the
// whole read-modify-write is atomic and no retry is needed (the lock is the
// concurrency control). Mirrors BadgerStore.UpdateFunc's contract. Unlike
// Update it does not auto-bump the service Generation — UpdateFunc is for
// focused status/scale writes that must not look like spec changes.
func (m *MemoryStore) UpdateFunc(ctx context.Context, resourceType types.ResourceType, namespace, name string, target interface{}, mutate func() error, opts ...UpdateOption) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	_ = ParseUpdateOptions(opts...)

	nsMap, ok := m.data[resourceType]
	if !ok {
		return fmt.Errorf("resource type %w: %s", ErrNotFound, resourceType)
	}
	objMap, ok := nsMap[namespace]
	if !ok {
		return fmt.Errorf("namespace %w: %s", ErrNotFound, namespace)
	}
	stored, exists := objMap[name]
	if !exists {
		return fmt.Errorf("object %w: %s", ErrNotFound, name)
	}

	// Load the current value into target (JSON round-trip mirrors Badger).
	// Zeroed first so the decode replaces rather than merges — matters when a
	// caller reuses one target across calls (see resetTarget).
	//
	// MARSHAL BEFORE RESET, and do not reorder these: this store hands out
	// the stored pointer itself, so when stored and target are the same
	// object, resetTarget zeroes the record. Capturing the bytes first is
	// what makes that safe.
	b, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("failed to serialize stored resource: %w", err)
	}
	resetTarget(target)
	if err := json.Unmarshal(b, target); err != nil {
		return fmt.Errorf("failed to deserialize resource: %w", err)
	}

	if err := mutate(); err != nil {
		if errors.Is(err, ErrSkipUpdate) {
			return nil
		}
		return err
	}

	switch v := target.(type) {
	case *types.Service:
		objMap[name] = *v
	default:
		objMap[name] = target
	}
	return nil
}

// DeleteFunc implements Store.DeleteFunc under the store's write lock, so
// no retry is needed. Like the rest of this store it emits no events.
func (m *MemoryStore) DeleteFunc(ctx context.Context, resourceType types.ResourceType, namespace, name string, target interface{}, check func() error, opts ...UpdateOption) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	_ = ParseUpdateOptions(opts...)

	nsMap, ok := m.data[resourceType]
	if !ok {
		return fmt.Errorf("resource type %w: %s", ErrNotFound, resourceType)
	}
	objMap, ok := nsMap[namespace]
	if !ok {
		return fmt.Errorf("namespace %w: %s", ErrNotFound, namespace)
	}
	stored, exists := objMap[name]
	if !exists {
		return fmt.Errorf("object %w: %s", ErrNotFound, name)
	}
	// Marshal before resetting target: this store may hand out the stored
	// pointer itself (see UpdateFunc).
	b, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("failed to serialize stored resource: %w", err)
	}
	resetTarget(target)
	if err := json.Unmarshal(b, target); err != nil {
		return fmt.Errorf("failed to deserialize resource: %w", err)
	}
	if err := check(); err != nil {
		if errors.Is(err, ErrSkipUpdate) {
			return nil
		}
		return err
	}
	delete(objMap, name)
	return nil
}

// Delete deletes an object from the memory store.
func (m *MemoryStore) Delete(ctx context.Context, resourceType types.ResourceType, namespace, name string) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	nsMap, ok := m.data[resourceType]
	if !ok {
		return fmt.Errorf("resource type %w: %s", ErrNotFound, resourceType)
	}

	objMap, ok := nsMap[namespace]
	if !ok {
		return fmt.Errorf("namespace %w: %s", ErrNotFound, namespace)
	}

	_, exists := objMap[name]
	if !exists {
		return fmt.Errorf("object %w: %s", ErrNotFound, name)
	}

	delete(objMap, name)
	return nil
}

// For testing, we provide minimal implementations of remaining interface methods

func (m *MemoryStore) GetHistory(ctx context.Context, resourceType types.ResourceType, namespace, name string) ([]HistoricalVersion, error) {
	return []HistoricalVersion{}, nil
}

func (m *MemoryStore) GetVersion(ctx context.Context, resourceType types.ResourceType, namespace, name, version string) (interface{}, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *MemoryStore) Transaction(ctx context.Context, fn func(ctx Transaction) error) error {
	return fmt.Errorf("not implemented")
}

func (m *MemoryStore) Watch(ctx context.Context, resourceType types.ResourceType, namespace string) (<-chan WatchEvent, error) {
	ch := make(chan WatchEvent)

	// For testing purposes, we'll keep the channel open and never close it
	// This prevents the infinite restart loop in controllers
	// In a real implementation, this would watch for actual changes

	go func() {
		// Wait for context cancellation
		<-ctx.Done()
		// Don't close the channel - let the context cancellation handle cleanup
	}()

	return ch, nil
}

// Helper methods for testing

// EnsureResourceType ensures that a resource type exists in the store
func (m *MemoryStore) EnsureResourceType(resourceType types.ResourceType) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if _, ok := m.data[resourceType]; !ok {
		m.data[resourceType] = make(map[string]map[string]interface{})
	}
}

// EnsureNamespace ensures that a namespace exists for a resource type
func (m *MemoryStore) EnsureNamespace(resourceType types.ResourceType, namespace string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	// First make sure resource type exists
	resourceMap, ok := m.data[resourceType]
	if !ok {
		resourceMap = make(map[string]map[string]interface{})
		m.data[resourceType] = resourceMap
	}

	// Then make sure namespace exists
	if _, ok := resourceMap[namespace]; !ok {
		resourceMap[namespace] = make(map[string]interface{})
	}
}
