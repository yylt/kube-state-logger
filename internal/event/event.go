// Package event provides Event normalization and bounded compact baselines.
package event

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"sync"
	"time"
)

func reference(r corev1.ObjectReference) map[string]any {
	m := map[string]any{}
	for k, v := range map[string]string{"apiVersion": r.APIVersion, "kind": r.Kind, "namespace": r.Namespace, "name": r.Name, "uid": string(r.UID), "resourceVersion": r.ResourceVersion, "fieldPath": r.FieldPath} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// Normalize returns the public event, effective count and SHA-256 content digest.
// API timestamps are included in the public map but excluded from the digest.
func Normalize(e *eventsv1.Event) (map[string]any, int64, [32]byte, error) {
	if e == nil {
		return nil, 0, [32]byte{}, fmt.Errorf("nil event")
	}
	if e.DeprecatedCount < 0 || (e.Series != nil && e.Series.Count < 0) {
		return nil, 0, [32]byte{}, fmt.Errorf("negative event count")
	}
	count := int64(1)
	if e.Series != nil {
		count = int64(e.Series.Count)
	} else if e.DeprecatedCount > 0 {
		count = int64(e.DeprecatedCount)
	}
	m := map[string]any{"type": e.Type, "reason": e.Reason, "message": e.Note, "action": e.Action, "regarding": reference(e.Regarding), "reportingController": e.ReportingController, "reportingInstance": e.ReportingInstance}
	if e.Related != nil {
		m["related"] = reference(*e.Related)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, 0, [32]byte{}, err
	}
	digest := sha256.Sum256(b)
	if !e.EventTime.IsZero() {
		m["eventTime"] = e.EventTime.UTC().Format(time.RFC3339Nano)
	}
	if e.Series != nil && !e.Series.LastObservedTime.IsZero() {
		m["series"] = map[string]any{"lastObservedTime": e.Series.LastObservedTime.UTC().Format(time.RFC3339Nano)}
	}
	if !e.DeprecatedFirstTimestamp.IsZero() {
		m["deprecatedFirstTimestamp"] = e.DeprecatedFirstTimestamp.UTC().Format(time.RFC3339Nano)
	}
	if !e.DeprecatedLastTimestamp.IsZero() {
		m["deprecatedLastTimestamp"] = e.DeprecatedLastTimestamp.UTC().Format(time.RFC3339Nano)
	}
	return m, count, digest, nil
}

// State never retains an Event or its message.
type State struct {
	RV          string
	Count       int64
	Fingerprint [32]byte
	Namespace   string
}

// Compare computes a candidate without modifying either state. op is initial/add/update.
func Compare(old State, exists bool, next State, op string) (emit bool, delta *int64, reason string) {
	if op == "initial" {
		return true, nil, "initial_list"
	}
	if !exists {
		if op == "add" {
			return true, nil, "first_observation"
		}
		return true, nil, "cache_miss"
	}
	if old.RV == next.RV {
		return false, nil, ""
	}
	if next.Count < old.Count {
		return true, nil, "count_reset"
	}
	d := next.Count - old.Count
	if d > 0 || next.Fingerprint != old.Fingerprint {
		return true, &d, ""
	}
	return false, nil, ""
}

type entry struct {
	uid   string
	state State
	bytes int64
}

// Cache is an exact LRU within a worker/partition. Its byte accounting is a
// conservative logical estimate (fixed entry allowance plus UID/RV bytes), not RSS.
// Every method is safe for concurrent use; Get refreshes recency.
type Cache struct {
	mu              sync.Mutex
	maxEntries      int
	maxBytes, bytes int64
	lru             *list.List
	entries         map[string]*list.Element
}

func NewCache(maxEntries int, maxBytes int64) *Cache {
	return &Cache{maxEntries: maxEntries, maxBytes: maxBytes, lru: list.New(), entries: map[string]*list.Element{}}
}
func (c *Cache) Get(uid string) (State, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[uid]
	if !ok {
		return State{}, false
	}
	c.lru.MoveToFront(e)
	return e.Value.(entry).state, true
}

// Put replaces a baseline, evicts oldest entries to fit, and reports whether the
// new entry was retained. Oversized entries remove their stale prior baseline.
func (c *Cache) Put(uid string, s State) (evicted int, stored bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[uid]; e != nil {
		c.remove(e)
	}
	size := int64(192 + len(uid) + len(s.RV) + len(s.Namespace))
	if c.maxEntries <= 0 || size > c.maxBytes {
		return 0, false
	}
	for c.lru.Len() >= c.maxEntries || c.bytes+size > c.maxBytes {
		c.remove(c.lru.Back())
		evicted++
	}
	e := c.lru.PushFront(entry{uid, s, size})
	c.entries[uid] = e
	c.bytes += size
	return evicted, true
}
func (c *Cache) remove(e *list.Element) {
	v := e.Value.(entry)
	delete(c.entries, v.uid)
	c.bytes -= v.bytes
	c.lru.Remove(e)
}
func (c *Cache) Delete(uid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[uid]; e != nil {
		c.remove(e)
	}
}
func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Init()
	clear(c.entries)
	c.bytes = 0
}

// ClearNamespace is an O(retained entries) relist-only operation.
func (c *Cache) ClearNamespace(namespace string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		if e.Value.(entry).state.Namespace == namespace {
			c.remove(e)
		}
	}
}

// LenNamespace counts retained baselines in a scope without changing LRU order.
// Empty namespace denotes all namespaces, as in a cluster-wide List.
func (c *Cache) LenNamespace(namespace string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if namespace == "" {
		return c.lru.Len()
	}
	count := 0
	for _, e := range c.entries {
		if e.Value.(entry).state.Namespace == namespace {
			count++
		}
	}
	return count
}
func (c *Cache) Len() int     { c.mu.Lock(); defer c.mu.Unlock(); return c.lru.Len() }
func (c *Cache) Bytes() int64 { c.mu.Lock(); defer c.mu.Unlock(); return c.bytes }
