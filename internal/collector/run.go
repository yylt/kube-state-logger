// Package collector owns explicit List/Watch cursors and UID-ordered processing.
package collector

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"kube-state-logger/internal/config"
	eventlogic "kube-state-logger/internal/event"
	"kube-state-logger/internal/filter"
	"kube-state-logger/internal/node"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

func Validate(c config.Config) (*filter.Filter, *filter.Filter, error) {
	if err := node.ValidateFields(c.Node.Fields); err != nil {
		return nil, nil, err
	}
	nf, err := filter.Compile("node", c.Node.CELs, c.CEL.MaxExpressionBytes)
	if err != nil {
		return nil, nil, err
	}
	ef, err := filter.Compile("event", c.Event.CELs, c.CEL.MaxExpressionBytes)
	return nf, ef, err
}
func (d *dispatch) retained(flow string, p *processors, scope string) int {
	counts := make(chan int, len(d.workers))
	for _, ch := range d.workers {
		ch <- task{inspect: func(i int) {
			if flow == "node" {
				counts <- len(p.nodes[i])
			} else {
				counts <- p.events[i].LenNamespace(scope)
			}
		}}
	}
	total := 0
	for range d.workers {
		total += <-counts
	}
	return total
}
func collect(ctx context.Context, client kubernetes.Interface, c config.Config, nf, ef *filter.Filter, out *output.Output, m *telemetry.Metrics, reason string) {
	p := &processors{cfg: c, nf: nf, ef: ef, out: out, metrics: m, budget: make(chan struct{}, 1)}
	for range c.Node.Workers {
		p.nodes = append(p.nodes, map[string]nodeState{})
	}
	for i := 0; i < c.Event.Workers; i++ {
		entries := c.Event.Cache.MaxEntries / c.Event.Workers
		if i < c.Event.Cache.MaxEntries%c.Event.Workers {
			entries++
		}
		bytes := c.Event.Cache.MaxBytes / int64(c.Event.Workers)
		if int64(i) < c.Event.Cache.MaxBytes%int64(c.Event.Workers) {
			bytes++
		}
		p.events = append(p.events, eventlogic.NewCache(entries, bytes))
	}
	nd := newDispatch(c.Node.Workers, c.Node.InputQueue.MaxRecords, c.Node.InputQueue.MaxBytes, p.node)
	ed := newDispatch(c.Event.Workers, c.Event.InputQueue.MaxRecords, c.Event.InputQueue.MaxBytes, p.event)
	nd.metrics = m
	nd.flow = "node"
	ed.metrics = m
	ed.flow = "event"
	nodes := client.CoreV1().Nodes()
	sources := []source{{flow: "node", list: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) { return nodes.List(ctx, o) }, watch: nodes.Watch}}
	namespaces := c.Event.Namespaces
	if len(namespaces) == 0 {
		namespaces = []string{""}
	}
	for _, ns := range namespaces {
		events := client.EventsV1().Events(ns)
		sources = append(sources, source{flow: "event", scope: ns, list: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			o.FieldSelector = c.Event.FieldSelector
			return events.List(ctx, o)
		}, watch: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			o.FieldSelector = c.Event.FieldSelector
			return events.Watch(ctx, o)
		}})
	}
	status := &streamStatus{states: map[string]bool{}, metrics: m}
	for _, s := range sources {
		status.states[s.flow+"/"+s.scope] = false
	}
	m.Set("collecting", "", "", 1)
	var wg sync.WaitGroup
	for _, s := range sources {
		wg.Add(1)
		go func(s source) {
			defer wg.Done()
			runStream(ctx, s, map[string]*dispatch{"node": nd, "event": ed}[s.flow], p, status, reason)
		}(s)
	}
	wg.Wait()
	m.Set("collecting", "", "", 0)
	m.Set("draining", "", "", 1)
	start := time.Now()
	nd.close()
	ed.close()
	out.CloseAndDrain()
	m.Set("drain_duration_seconds", "", "", time.Since(start).Seconds())
}

// Run does not return until all accepted work and output have drained. Lease loss
// never re-enters election; stdout may block indefinitely without an external kill.
type observedLock struct {
	resourcelock.Interface
	acquired atomic.Bool
	metrics  *telemetry.Metrics
}

func (l *observedLock) RecordEvent(s string) {
	if s == "became leader" {
		l.acquired.Store(true)
		l.metrics.Set("leader", "", "", 1)
	}
	l.Interface.RecordEvent(s)
}
func Run(ctx context.Context, client kubernetes.Interface, c config.Config, nf, ef *filter.Filter, out *output.Output, m *telemetry.Metrics) error {
	if !c.LeaderElection.Enabled {
		collect(ctx, client, c, nf, ef, out, m, "startup")
		return nil
	}
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	identity := host + "_" + string(uuid.NewUUID())
	l := c.LeaderElection
	lock := &resourcelock.LeaseLock{LeaseMeta: metav1.ObjectMeta{Name: l.Name, Namespace: l.Namespace}, Client: client.CoordinationV1(), LockConfig: resourcelock.ResourceLockConfig{Identity: identity}}
	// ReleaseOnCancel=false: releasing before draining would create an avoidable overlap.
	var wg sync.WaitGroup
	observed := &observedLock{Interface: lock, metrics: m}
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{Lock: observed, LeaseDuration: l.LeaseDuration, RenewDeadline: l.RenewDeadline, RetryPeriod: l.RetryPeriod, ReleaseOnCancel: false, Callbacks: leaderelection.LeaderCallbacks{
		OnStartedLeading: func(leaderCtx context.Context) {
			defer wg.Done()
			collect(leaderCtx, client, c, nf, ef, out, m, "takeover")
		}, OnStoppedLeading: func() { m.Set("leader", "", "", 0) },
	}})
	if err != nil {
		return fmt.Errorf("leader election: %w", err)
	}
	// client-go starts OnStartedLeading asynchronously only after acquisition. The
	// acquisition hook must register its waiter before Run can return; use the
	// elector leadership state to distinguish standby cancellation.
	wg.Add(1)
	elector.Run(ctx)
	if !observed.acquired.Load() {
		wg.Done()
	}
	wg.Wait()
	out.CloseAndDrain()
	return nil
}
