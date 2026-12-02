package collector

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

type source struct {
	flow, scope string
	list        func(context.Context, metav1.ListOptions) (runtime.Object, error)
	watch       func(context.Context, metav1.ListOptions) (watch.Interface, error)
}
type streamStatus struct {
	mu        sync.Mutex
	states    map[string]bool
	baselines map[string]bool
	metrics   *telemetry.Metrics
}

func (s *streamStatus) set(flow, scope string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[flow+"/"+scope] = ok
	all := true
	for key, value := range s.states {
		if len(key) > len(flow) && key[:len(flow)+1] == flow+"/" && !value {
			all = false
		}
	}
	v := 0.
	if all {
		v = 1
	}
	s.metrics.Set("stream_available", flow, "", v)
}
func (s *streamStatus) baseline(flow, scope string, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baselines == nil {
		s.baselines = map[string]bool{}
		for key := range s.states {
			s.baselines[key] = false
		}
	}
	s.baselines[flow+"/"+scope] = ready
	v := 1.
	for key, ok := range s.baselines {
		if len(key) > len(flow) && key[:len(flow)+1] == flow+"/" && !ok {
			v = 0
		}
	}
	s.metrics.Set("baseline_ready", flow, "", v)
}
func retry(ctx context.Context, attempt int, err error) bool {
	n := min(attempt, 6)
	d := time.Second * time.Duration(1<<n)
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		d = 60 * time.Second
	}
	d = time.Duration(float64(d) * (0.8 + rand.Float64()*0.4))
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func runStream(ctx context.Context, s source, d *dispatch, p *processors, status *streamStatus, reason string) {
	rv := ""
	listing := true
	attempt := 0
	gap := func(why string) {
		d.barrier()
		p.out.Marker(s.flow, "internal.gap", why, output.Record{"lastResourceVersion": rv, "namespace": s.scope})
		p.metrics.Count("gaps_total", s.flow, why)
		d.reset(s.scope)
		if s.flow == "node" {
			select {
			case <-p.budget:
			default:
			}
		}
		rv = ""
		listing = true
		reason = why
		status.baseline(s.flow, s.scope, false)
	}
	for ctx.Err() == nil {
		if listing {
			p.out.Marker(s.flow, "internal.baseline_start", reason, output.Record{"namespace": s.scope})
			d.reset(s.scope)
			token := ""
			listRV := ""
			listed := 0
			var listErr error
			for {
				page, err := s.list(ctx, metav1.ListOptions{Limit: 500, Continue: token})
				if err != nil {
					listErr = err
					break
				}
				lm, err := meta.ListAccessor(page)
				if err != nil {
					listErr = err
					break
				}
				if listRV == "" {
					listRV = lm.GetResourceVersion()
				} else if listRV != lm.GetResourceVersion() {
					listErr = fmt.Errorf("inconsistent paginated resourceVersion")
					break
				}
				items, err := meta.ExtractList(page)
				if err != nil {
					listErr = err
					break
				}
				for _, o := range items {
					if err = accept(ctx, s.flow, d, o, watch.Added, true, p); err != nil {
						listErr = err
						break
					}
					listed++
				}
				if listErr != nil {
					break
				}
				token = lm.GetContinue()
				if token == "" {
					break
				}
			}
			if listErr != nil {
				if ctx.Err() != nil {
					break
				}
				status.set(s.flow, s.scope, false)
				p.out.Diagnostic("list_error", s.flow+": "+listErr.Error())
				gap("list_failed")
				if !retry(ctx, attempt, listErr) {
					break
				}
				attempt++
				continue
			}
			d.barrier()
			if s.flow == "node" && p.degraded.Load() {
				gap("baseline_budget")
				if !retry(ctx, 6, nil) {
					break
				}
				continue
			}
			rv = listRV
			listing = false
			attempt = 0
			// All caches are worker-owned. Read retained sizes through a worker barrier task below.
			retained := d.retained(s.flow, p, s.scope)
			p.out.Marker(s.flow, "internal.baseline_ready", reason, output.Record{"listedObjects": listed, "retainedObjects": retained, "namespace": s.scope})
			status.baseline(s.flow, s.scope, true)
		}
		w, err := s.watch(ctx, metav1.ListOptions{ResourceVersion: rv, AllowWatchBookmarks: true, TimeoutSeconds: ptr(int64(300))})
		if err != nil {
			status.set(s.flow, s.scope, false)
			p.out.Diagnostic("watch_error", s.flow+": "+err.Error())
			if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
				gap("expired")
			}
			if !retry(ctx, attempt, err) {
				break
			}
			attempt++
			continue
		}
		status.set(s.flow, s.scope, true)
		var watchErr error
		watching := true
		var budget <-chan struct{}
		if s.flow == "node" {
			budget = p.budget
		}
		for watching {
			select {
			case <-budget:
				watchErr = fmt.Errorf("baseline budget exceeded")
				watching = false
			case <-ctx.Done():
				watching = false
			case e, ok := <-w.ResultChan():
				if !ok {
					watching = false
					break
				}
				if e.Type == watch.Error {
					watchErr = apierrors.FromObject(e.Object)
					watching = false
					break
				}
				if e.Type == watch.Bookmark {
					if m, err := meta.Accessor(e.Object); err == nil {
						rv = m.GetResourceVersion()
					}
					continue
				}
				if e.Type != watch.Added && e.Type != watch.Modified && e.Type != watch.Deleted {
					continue
				}
				if err = accept(ctx, s.flow, d, e.Object, e.Type, false, p); err != nil {
					watchErr = err
					watching = false
					break
				}
				m, _ := meta.Accessor(e.Object)
				rv = m.GetResourceVersion()
				if s.flow == "node" && p.degraded.Load() {
					watchErr = fmt.Errorf("baseline budget exceeded")
					watching = false
				}
			}
		}
		w.Stop()
		if ctx.Err() != nil {
			break
		}
		status.set(s.flow, s.scope, false)
		why := "disconnect"
		if apierrors.IsResourceExpired(watchErr) || apierrors.IsGone(watchErr) {
			why = "expired"
			gap(why)
		} else if s.flow == "node" && p.degraded.Load() {
			why = "baseline_budget"
			gap(why)
		}
		p.metrics.Count("watch_reconnects_total", s.flow, why)
		if watchErr != nil {
			p.out.Diagnostic("watch_error", watchErr.Error())
		}
		if !retry(ctx, attempt, watchErr) {
			break
		}
		attempt++
	}
	status.set(s.flow, s.scope, false)
}
func ptr[T any](v T) *T { return &v }
func accept(ctx context.Context, flow string, d *dispatch, o runtime.Object, typ watch.EventType, initial bool, p *processors) error {
	m, err := meta.Accessor(o)
	if err != nil {
		return err
	}
	size := int64(1)
	if s, ok := o.(interface{ Size() int }); ok {
		size = int64(s.Size())*2 + 256
	} else {
		return fmt.Errorf("unsupported API object %T", o)
	}
	if size > d.maxBytes {
		p.metrics.Count("input_oversize_total", flow, "")
	}
	if err = d.submit(ctx, string(m.GetUID()), task{object: o, typ: typ, initial: initial, at: time.Now(), size: size}); err != nil {
		return err
	}
	p.metrics.Count("received_total", flow, "")
	p.metrics.Set("last_received_timestamp_seconds", flow, "", float64(time.Now().Unix()))
	return nil
}
