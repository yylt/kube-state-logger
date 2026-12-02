package collector

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"kube-state-logger/internal/config"
	eventlogic "kube-state-logger/internal/event"
	"kube-state-logger/internal/filter"
	"kube-state-logger/internal/node"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

type nodeState struct {
	rv    string
	state map[string]any
	size  int64
}
type processors struct {
	nodes        []map[string]nodeState
	events       []*eventlogic.Cache
	nodeBytes    atomic.Int64
	cacheMu      sync.Mutex
	cacheEntries atomic.Int64
	cacheBytes   atomic.Int64
	degraded     atomic.Bool
	budget       chan struct{}
	cfg          config.Config
	nf, ef       *filter.Filter
	out          *output.Output
	metrics      *telemetry.Metrics
}

func identity(o metav1.Object, flow string) map[string]any {
	api, kind := "v1", "Node"
	if flow == "event" {
		api, kind = "events.k8s.io/v1", "Event"
	}
	m := map[string]any{"apiVersion": api, "kind": kind, "name": o.GetName(), "uid": string(o.GetUID())}
	if o.GetNamespace() != "" {
		m["namespace"] = o.GetNamespace()
	}
	return m
}
func (p *processors) accept(flow string, f *filter.Filter, vars map[string]any) bool {
	ok, errs := f.Eval(vars)
	for range errs {
		p.metrics.Count("cel_evaluations_total", flow, "error")
		p.out.Diagnostic("cel_error", flow+" CEL evaluation failed")
	}
	outcome := "reject"
	if ok {
		outcome = "accept"
	}
	p.metrics.Count("cel_evaluations_total", flow, outcome)
	return ok
}
func (p *processors) node(i int, t task) {
	states := p.nodes[i]
	if t.reset {
		for k, s := range states {
			p.nodeBytes.Add(-s.size)
			delete(states, k)
		}
		p.degraded.Store(false)
		return
	}
	n := t.object.(*corev1.Node)
	uid := string(n.UID)
	old, known := states[uid]
	defer p.processed("node", t.at)
	defer func() { p.metrics.Set("baseline_bytes", "node", "", float64(p.nodeBytes.Load())) }()
	if p.degraded.Load() {
		return
	}
	if t.typ != watch.Deleted && known && old.rv == n.ResourceVersion {
		return
	}
	obj := identity(n, "node")
	record := output.Record{"timestamp": t.at.UTC().Format(timeFormat), "object": obj, "resourceVersion": n.ResourceVersion}
	op := "add"
	var before, after any
	paths := []string{""}
	if t.typ == watch.Deleted {
		if !known {
			return
		}
		delete(states, uid)
		p.nodeBytes.Add(-old.size)
		op = "delete"
		before = old.state
		record["kind"] = "node.delete"
	} else {
		projection, err := node.Project(n, p.cfg.Node.Fields)
		if err != nil {
			if known {
				delete(states, uid)
				p.nodeBytes.Add(-old.size)
			}
			p.out.Diagnostic("projection_error", err.Error())
			return
		}
		data, _ := json.Marshal(projection)
		size := int64(len(data) + len(uid) + len(n.ResourceVersion) + 128)
		delta := size - old.size
		if delta > 0 {
			total := p.nodeBytes.Add(delta)
			if total > p.cfg.Node.BaselineMaxBytes {
				p.nodeBytes.Add(-delta)
				p.degraded.Store(true)
				select {
				case p.budget <- struct{}{}:
				default:
				}
				p.out.Diagnostic("baseline_budget", "Node baseline budget exceeded; narrow fields or increase budget")
				return
			}
		} else {
			p.nodeBytes.Add(delta)
		}
		states[uid] = nodeState{n.ResourceVersion, projection, size}
		after = projection
		if t.initial {
			op = "snapshot"
			paths = []string{}
			record["kind"] = "node.snapshot"
			record["state"] = projection
			if !p.cfg.Node.EmitInitialSnapshots {
				return
			}
		} else if known {
			op = "update"
			before = old.state
			changes := node.Diff(old.state, projection)
			if len(changes) == 0 {
				return
			}
			paths = nil
			for _, c := range changes {
				paths = append(paths, c.Path)
			}
			record["kind"] = "node.diff"
			encodedChanges := make([]map[string]any, 0, len(changes))
			for _, c := range changes {
				change := map[string]any{"path": c.Path, "oldExists": c.OldExists, "newExists": c.NewExists}
				if c.OldExists {
					change["old"] = c.Old
				}
				if c.NewExists {
					change["new"] = c.New
				}
				encodedChanges = append(encodedChanges, change)
			}
			record["changes"] = encodedChanges
		} else {
			record["kind"] = "node.add"
			record["state"] = projection
			if t.typ == watch.Modified {
				record["baselineReason"] = "first_observation"
			}
		}
	}
	if p.accept("node", p.nf, map[string]any{"op": op, "object": obj, "old": before, "new": after, "changedPaths": paths}) {
		p.out.Emit("node", record)
	}
}
func (p *processors) event(i int, t task) {
	cache := p.events[i]
	oldEntries, oldBytes := cache.Len(), cache.Bytes()
	defer func() {
		p.cacheMu.Lock()
		defer p.cacheMu.Unlock()
		entries := p.cacheEntries.Add(int64(cache.Len() - oldEntries))
		bytes := p.cacheBytes.Add(cache.Bytes() - oldBytes)
		p.metrics.Set("event_cache_entries", "event", "", float64(entries))
		p.metrics.Set("event_cache_bytes", "event", "", float64(bytes))
	}()
	if t.reset {
		if t.scope == "" {
			cache.Clear()
		} else {
			cache.ClearNamespace(t.scope)
		}
		return
	}
	e := t.object.(*eventsv1.Event)
	uid := string(e.UID)
	defer p.processed("event", t.at)
	if t.typ == watch.Deleted {
		cache.Delete(uid)
		return
	}
	old, known := cache.Get(uid)
	if known && old.RV == e.ResourceVersion {
		return
	}
	content, count, fp, err := eventlogic.Normalize(e)
	if err != nil {
		cache.Delete(uid)
		p.out.Diagnostic("event_invalid", err.Error())
		return
	}
	next := eventlogic.State{RV: e.ResourceVersion, Count: count, Fingerprint: fp, Namespace: e.Namespace}
	op := "update"
	if t.initial {
		op = "initial"
	} else if t.typ == watch.Added {
		op = "add"
	}
	emit, delta, reason := eventlogic.Compare(old, known, next, op)
	evicted, stored := cache.Put(uid, next)
	for range evicted {
		p.metrics.Count("event_cache_evictions_total", "event", "")
	}
	if !stored {
		p.metrics.Count("event_cache_oversize_total", "event", "")
	}

	if !emit || (t.initial && !p.cfg.Event.EmitInitialEvents) {
		return
	}
	obj := identity(e, "event")
	var d any
	if delta != nil {
		d = *delta
	}
	if !p.accept("event", p.ef, map[string]any{"op": op, "object": obj, "event": content, "count": count, "delta": d, "baselineReason": reason}) {
		return
	}
	r := output.Record{"timestamp": t.at.UTC().Format(timeFormat), "kind": "event", "object": obj, "resourceVersion": e.ResourceVersion, "op": op, "event": content, "count": count, "delta": d}
	if reason != "" {
		r["baselineReason"] = reason
	}
	p.out.Emit("event", r)
}

func (p *processors) processed(flow string, at time.Time) {
	p.metrics.Count("processed_total", flow, "")
	p.metrics.Set("last_processed_timestamp_seconds", flow, "", float64(time.Now().Unix()))
	p.metrics.Observe("processing_duration_seconds", flow, time.Since(at).Seconds())
}

const timeFormat = "2006-01-02T15:04:05.999999999Z07:00"
