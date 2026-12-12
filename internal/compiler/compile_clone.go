package compiler

import (
	"bytes"
	"reflect"
	"slices"
	"sync"

	"github.com/hashicorp/hcl/v2"

	"scenery.sh/internal/scn"
)

// sharedCloneTypes are immutable parse artifacts that a clone shares instead
// of copying: nothing mutates an HCL file or a position index after parsing.
var sharedCloneTypes = map[reflect.Type]bool{
	reflect.TypeFor[*hcl.File]():          true,
	reflect.TypeFor[*scn.PositionIndex](): true,
}

// cloneResult returns a deep copy of result that shares no mutable memory
// with it, so a remembered graph never observes a caller's mutations. It
// returns false when the graph holds a value it cannot copy safely (an
// unexported reference, a function or a channel); callers then compile anew.
func cloneResult(result *Result) (*Result, bool) {
	c := cloner{references: map[cloneReference]reflect.Value{}}
	cloned := c.value(reflect.ValueOf(result))
	if c.failed {
		return nil, false
	}
	return cloned.Interface().(*Result), true
}

// cloneReference identifies one pointer or map so shared references stay
// shared (and cycles terminate) in the copy.
type cloneReference struct {
	typ reflect.Type
	ptr uintptr
}

type cloner struct {
	references map[cloneReference]reflect.Value
	failed     bool
}

// plainCloneTypes caches whether a type holds no references at all, so its
// values are copied by assignment and slices of it by one bulk copy.
var plainCloneTypes sync.Map // reflect.Type -> bool

func plainCloneType(t reflect.Type) bool {
	if cached, ok := plainCloneTypes.Load(t); ok {
		return cached.(bool)
	}
	plain := false
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String:
		plain = true
	case reflect.Array:
		plain = plainCloneType(t.Elem())
	case reflect.Struct:
		plain = true
		for i := range t.NumField() {
			if !plainCloneType(t.Field(i).Type) {
				plain = false
				break
			}
		}
	}
	plainCloneTypes.Store(t, plain)
	return plain
}

func (c *cloner) value(src reflect.Value) reflect.Value {
	if c.failed || plainCloneType(src.Type()) {
		return src
	}
	if src.CanInterface() {
		// Specs, attributes and provenance are JSON-shaped trees; copying
		// them without reflection keeps a clone far cheaper than a compile.
		switch typed := src.Interface().(type) {
		case map[string]any, []any, map[string]string, []string:
			return reflect.ValueOf(c.dynamic(typed)).Convert(src.Type())
		case []scn.ConcreteToken:
			return reflect.ValueOf(cloneConcreteTokens(typed))
		case []scn.ConcreteComment:
			return reflect.ValueOf(cloneConcreteComments(typed))
		}
	}
	switch src.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String:
		return src
	case reflect.Pointer:
		if src.IsNil() || sharedCloneTypes[src.Type()] {
			return src
		}
		key := cloneReference{typ: src.Type(), ptr: src.Pointer()}
		if dst, ok := c.references[key]; ok {
			return dst
		}
		dst := reflect.New(src.Type().Elem())
		c.references[key] = dst
		dst.Elem().Set(c.value(src.Elem()))
		return dst
	case reflect.Interface:
		if src.IsNil() {
			return src
		}
		dst := reflect.New(src.Type()).Elem()
		dst.Set(c.value(src.Elem()))
		return dst
	case reflect.Slice:
		if src.IsNil() {
			return src
		}
		if src.Type().Elem().Kind() == reflect.Uint8 {
			dst := reflect.New(src.Type()).Elem()
			dst.SetBytes(bytes.Clone(src.Bytes()))
			return dst
		}
		dst := reflect.MakeSlice(src.Type(), src.Len(), src.Len())
		if plainCloneType(src.Type().Elem()) {
			reflect.Copy(dst, src)
			return dst
		}
		for i := range src.Len() {
			dst.Index(i).Set(c.value(src.Index(i)))
		}
		return dst
	case reflect.Array:
		dst := reflect.New(src.Type()).Elem()
		for i := range src.Len() {
			dst.Index(i).Set(c.value(src.Index(i)))
		}
		return dst
	case reflect.Map:
		if src.IsNil() {
			return src
		}
		key := cloneReference{typ: src.Type(), ptr: src.Pointer()}
		if dst, ok := c.references[key]; ok {
			return dst
		}
		dst := reflect.MakeMapWithSize(src.Type(), src.Len())
		c.references[key] = dst
		iter := src.MapRange()
		for iter.Next() {
			dst.SetMapIndex(c.value(iter.Key()), c.value(iter.Value()))
		}
		return dst
	case reflect.Struct:
		dst := reflect.New(src.Type()).Elem()
		dst.Set(src)
		for i := range src.NumField() {
			field := src.Type().Field(i)
			if field.IsExported() {
				dst.Field(i).Set(c.value(src.Field(i)))
				continue
			}
			if !c.unexportedShareable(src.Field(i)) {
				c.failed = true
				return src
			}
		}
		return dst
	default:
		// Functions, channels and unsafe pointers have no safe deep copy.
		if src.IsZero() {
			return src
		}
		c.failed = true
		return src
	}
}

// unexportedShareable reports whether an unexported field is safe to share
// by value: a scalar, a nil reference, or an immutable shared type.
func (c *cloner) unexportedShareable(field reflect.Value) bool {
	switch field.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return field.IsNil() || sharedCloneTypes[field.Type()]
	case reflect.Struct, reflect.Array:
		return field.IsZero()
	default:
		return true
	}
}

// dynamic deep-copies a JSON-shaped value without reflection, falling back to
// the reflective copy for any other dynamic type.
func (c *cloner) dynamic(value any) any {
	switch typed := value.(type) {
	case nil, string, bool, float64, float32, int, int64, int32, uint64, uint32, uint:
		return typed
	case map[string]any:
		if typed == nil {
			return typed
		}
		key := cloneReference{typ: reflect.TypeFor[map[string]any](), ptr: reflect.ValueOf(typed).Pointer()}
		if dst, ok := c.references[key]; ok {
			return dst.Interface()
		}
		copied := make(map[string]any, len(typed))
		c.references[key] = reflect.ValueOf(copied)
		for key, item := range typed {
			copied[key] = c.dynamic(item)
		}
		return copied
	case []any:
		if typed == nil {
			return typed
		}
		copied := make([]any, len(typed))
		for i, item := range typed {
			copied[i] = c.dynamic(item)
		}
		return copied
	case map[string]string:
		if typed == nil {
			return typed
		}
		copied := make(map[string]string, len(typed))
		for key, item := range typed {
			copied[key] = item
		}
		return copied
	case []string:
		if typed == nil {
			return typed
		}
		return append([]string(nil), typed...)
	default:
		cloned := c.value(reflect.ValueOf(value))
		if c.failed {
			return value
		}
		return cloned.Interface()
	}
}

// cloneConcreteTokens copies a token stream with one byte arena instead of
// one allocation per token.
func cloneConcreteTokens(tokens []scn.ConcreteToken) []scn.ConcreteToken {
	if tokens == nil {
		return nil
	}
	size := 0
	for _, token := range tokens {
		size += len(token.Bytes)
	}
	arena := make([]byte, 0, size)
	copied := slices.Clone(tokens)
	for i, token := range tokens {
		if token.Bytes != nil {
			start := len(arena)
			arena = append(arena, token.Bytes...)
			copied[i].Bytes = arena[start:len(arena):len(arena)]
		}
	}
	return copied
}

func cloneConcreteComments(comments []scn.ConcreteComment) []scn.ConcreteComment {
	if comments == nil {
		return nil
	}
	copied := slices.Clone(comments)
	for i, comment := range comments {
		copied[i].Bytes = bytes.Clone(comment.Bytes)
	}
	return copied
}
