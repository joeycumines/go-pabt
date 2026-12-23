//go:build example

package game

import (
	"reflect"
	"sync"
	"unsafe"
)

// MaxEventLogEntries bounds the authoritative server event log. The log is a
// rolling window: once full, the oldest records are dropped.
const MaxEventLogEntries = 2048

// EventRecord is one authoritative server event with its sequence number and
// the tick it happened on.
type EventRecord struct {
	Seq  uint64 `json:"seq"`
	Tick int    `json:"tick"`
	Type string `json:"type"`
	Data any    `json:"data,omitempty"`
}

// EventQuery filters the event log by type and tick window. HasFrom/HasTo
// distinguish "no bound" from "bound at tick 0".
type EventQuery struct {
	Type     string
	FromTick int
	ToTick   int
	HasFrom  bool
	HasTo    bool
}

// eventLog is a thread-safe rolling buffer of authoritative server events.
type eventLog struct {
	mu      sync.RWMutex
	nextSeq uint64
	records []EventRecord
}

// append records one event and trims the buffer to its bounded size.
func (el *eventLog) append(tick int, evt Event) {
	el.mu.Lock()
	defer el.mu.Unlock()
	el.nextSeq++
	el.records = append(el.records, EventRecord{
		Seq:  el.nextSeq,
		Tick: tick,
		Type: evt.Type,
		Data: evt.Data,
	})
	if len(el.records) > MaxEventLogEntries {
		el.records = el.records[len(el.records)-MaxEventLogEntries:]
	}
}

func (el *eventLog) reset() {
	el.mu.Lock()
	defer el.mu.Unlock()
	el.records = nil
	el.nextSeq = 0
}

// snapshot returns a defensive copy of the log.
func (el *eventLog) snapshot() []EventRecord {
	el.mu.RLock()
	defer el.mu.RUnlock()
	out := make([]EventRecord, len(el.records))
	for i, r := range el.records {
		out[i] = cloneEventRecord(r)
	}
	return out
}

// cloneEventRecord copies every mutable payload container EventRecord holds by
// reference, including containers nested inside map or slice payloads. Event
// producers attach position slices, so a shallow copy would still let a
// consumer alter the authoritative log through a returned record.
func cloneEventRecord(r EventRecord) EventRecord {
	if r.Data == nil {
		return r
	}
	src := reflect.New(reflect.TypeOf(r.Data)).Elem()
	src.Set(reflect.ValueOf(r.Data))
	r.Data = cloneEventValue(src, map[cloneKey]reflect.Value{}).Interface()
	return r
}

// cloneKey distinguishes containers that share an address but have different
// types, so a slice and a pointer to its first element cannot collide.
type cloneKey struct {
	typ reflect.Type
	ptr uintptr
}

func keyFor(v reflect.Value) cloneKey {
	return cloneKey{typ: v.Type(), ptr: v.Pointer()}
}

// cloneEventValue deep-copies maps, slices, pointers, and interfaces. Scalars
// and value structs (including maze.Vec2) are copied by assignment. A visited
// set makes cyclic payloads terminate instead of overflowing the stack; the
// clone preserves the cycle shape rather than aliasing the original.
// Unexported struct fields are cloned through unsafe so the copy keeps their
// values without aliasing the original.
func cloneEventValue(v reflect.Value, visited map[cloneKey]reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		if existing, ok := visited[keyFor(v)]; ok {
			return existing
		}
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		clone := reflect.New(v.Type()).Elem()
		clone.Set(cloneEventValue(v.Elem(), visited))
		return clone
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		if existing, ok := visited[keyFor(v)]; ok {
			return existing
		}
		clone := reflect.MakeMapWithSize(v.Type(), v.Len())
		visited[keyFor(v)] = clone
		iter := v.MapRange()
		for iter.Next() {
			clone.SetMapIndex(iter.Key(), cloneEventValue(iter.Value(), visited))
		}
		return clone
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		if existing, ok := visited[keyFor(v)]; ok {
			return existing
		}
		clone := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		visited[keyFor(v)] = clone
		for i := 0; i < v.Len(); i++ {
			clone.Index(i).Set(cloneEventValue(v.Index(i), visited))
		}
		return clone
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		clone := reflect.New(v.Type().Elem())
		visited[keyFor(v)] = clone
		clone.Elem().Set(cloneEventValue(v.Elem(), visited))
		return clone
	case reflect.Array:
		clone := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			clone.Index(i).Set(cloneEventValue(v.Index(i), visited))
		}
		return clone
	case reflect.Struct:
		clone := reflect.New(v.Type()).Elem()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			target := clone.Field(i)
			if !target.CanSet() {
				// The clone's field is addressable (it came from reflect.New),
				// so only the source flag needs clearing. Map values are never
				// addressable; copy the whole struct into an addressable source
				// before reaching its unexported fields.
				target = reflect.NewAt(target.Type(), unsafe.Pointer(target.UnsafeAddr())).Elem()
				if field.CanAddr() {
					field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
				} else {
					// Map values are copied into an addressable container via
					// unsafe: reflect.New(...).Elem().Set(v) would itself reject
					// an unexported struct value.
					box := reflect.New(v.Type())
					reflect.NewAt(v.Type(), unsafe.Pointer(box.Pointer())).Elem().Set(v)
					box = reflect.NewAt(v.Type(), unsafe.Pointer(box.Pointer()))
					field = box.Elem().Field(i)
					field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
				}
			}
			target.Set(cloneEventValue(field, visited))
		}
		return clone
	default:
		return v
	}
}

// query filters the log by type and tick window.
func (el *eventLog) query(q EventQuery) []EventRecord {
	el.mu.RLock()
	defer el.mu.RUnlock()
	out := make([]EventRecord, 0, len(el.records))
	for _, r := range el.records {
		if q.Type != "" && r.Type != q.Type {
			continue
		}
		if q.HasFrom && r.Tick < q.FromTick {
			continue
		}
		if q.HasTo && r.Tick > q.ToTick {
			continue
		}
		out = append(out, cloneEventRecord(r))
	}
	return out
}
