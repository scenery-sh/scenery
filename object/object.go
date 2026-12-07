// Package object defines the object-store capability used by generated
// constructor injection.
package object

import "scenery.sh/storage"

type Store = storage.Store
type Object = storage.Object
type PutOptions = storage.PutOptions
type GetOptions = storage.GetOptions
type ListOptions = storage.ListOptions
type ListPage = storage.ListPage
type StagedObjectRef = storage.StagedObjectRef
type StagedStore = storage.StagedStore
