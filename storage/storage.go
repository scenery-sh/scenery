package storage

import (
	"context"
	"fmt"
	"io"
	"scenery.sh/internal/storagefs"
	"scenery.sh/runtime/shared"
	"strings"
)

const (
	DefaultListLimit = 100
	MaxListLimit     = 1000
)

type Store interface {
	Put(ctx context.Context, key string, body io.Reader, opts PutOptions) (*Object, error)
	Get(ctx context.Context, key string, opts GetOptions) (io.ReadCloser, *Object, error)
	Head(ctx context.Context, key string) (*Object, error)
	List(ctx context.Context, opts ListOptions) (*ListPage, error)
	Delete(ctx context.Context, key string, opts DeleteOptions) error
	// DeletePrefix may partially complete; it does not roll back deleted objects.
	DeletePrefix(ctx context.Context, prefix string) error
}

type Object = storagefs.Object
type PutOptions = storagefs.PutOptions
type GetOptions = storagefs.GetOptions
type DeleteOptions = storagefs.DeleteOptions
type ListOptions = storagefs.ListOptions
type ListPage = storagefs.ListPage
type StagedObjectRef = shared.StagedObjectRef

// StagedStore is implemented by Host-backed worker stores that support
// committing or discarding Host-staged streaming uploads in one capability call.
type StagedStore interface {
	CommitStaged(ctx context.Context, key string, staged StagedObjectRef, opts PutOptions) (*Object, error)
	DiscardStaged(ctx context.Context, staged StagedObjectRef) error
}

// StagedUpload returns the Host-staged upload reference attached to ctx, if present.
func StagedUpload(ctx context.Context) (StagedObjectRef, bool) {
	return shared.StagedUpload(ctx)
}

// CommitStaged commits a Host-staged upload directly to key in store without
// copying object bytes through the worker process.
func CommitStaged(ctx context.Context, store Store, key string, staged StagedObjectRef, opts PutOptions) (*Object, error) {
	if store == nil {
		return nil, &NotConfiguredError{}
	}
	stagedStore, ok := store.(StagedStore)
	if !ok {
		return nil, fmt.Errorf("%w: store does not support Host-staged uploads", ErrInvalidInput)
	}
	return stagedStore.CommitStaged(ctx, key, staged, opts)
}

// DiscardStaged explicitly discards an uncommitted Host-staged upload.
func DiscardStaged(ctx context.Context, store Store, staged StagedObjectRef) error {
	if store == nil {
		return &NotConfiguredError{}
	}
	stagedStore, ok := store.(StagedStore)
	if !ok {
		return fmt.Errorf("%w: store does not support Host-staged uploads", ErrInvalidInput)
	}
	return stagedStore.DiscardStaged(ctx, staged)
}

func Default(ctx context.Context) (Store, error) {
	return Named(ctx, "")
}

func Named(ctx context.Context, name string) (Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := loadRuntimeConfig()
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(cfg.Default)
	}
	if name == "" {
		return nil, &NotConfiguredError{}
	}
	store, ok := cfg.Stores[name]
	if !ok {
		return nil, &NotConfiguredError{Store: name}
	}
	return newRuntimeStore(name, store, cfg.Namespace)
}
