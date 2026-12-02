package collector

import (
	"context"
	"hash/fnv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"kube-state-logger/internal/telemetry"
)

type task struct {
	object  runtime.Object
	typ     watch.EventType
	initial bool
	at      time.Time
	size    int64
	barrier chan struct{}
	reset   bool
	scope   string
	inspect func(int)
}

// dispatch reserves a shared per-flow budget before routing to UID-fixed FIFO workers.
// Oversized objects may occupy the empty flow alone; queued + processing objects count.
type dispatch struct {
	mu         sync.Mutex
	records    int
	bytes      int64
	maxRecords int
	maxBytes   int64
	changed    chan struct{}
	workers    []chan task
	wg         sync.WaitGroup
	handle     func(int, task)
	metrics    *telemetry.Metrics
	flow       string
}

func newDispatch(n, records int, bytes int64, handle func(int, task)) *dispatch {
	d := &dispatch{maxRecords: records, maxBytes: bytes, changed: make(chan struct{}), handle: handle}
	for i := 0; i < n; i++ {
		ch := make(chan task, records)
		d.workers = append(d.workers, ch)
		d.wg.Add(1)
		go func(i int) {
			defer d.wg.Done()
			for t := range ch {
				if t.inspect != nil {
					t.inspect(i)
					continue
				}
				if t.barrier != nil {
					close(t.barrier)
					continue
				}
				handle(i, t)
				if t.size > 0 {
					d.mu.Lock()
					d.records--
					d.bytes -= t.size
					d.gauges()
					close(d.changed)
					d.changed = make(chan struct{})
					d.mu.Unlock()
				}
			}
		}(i)
	}
	return d
}
func (d *dispatch) submit(ctx context.Context, uid string, t task) error {
	d.mu.Lock()
	for d.records >= d.maxRecords || (d.bytes+t.size > d.maxBytes && d.records != 0) {
		ch := d.changed
		d.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
		d.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		d.mu.Unlock()
		return err
	}
	d.records++
	d.bytes += t.size
	d.gauges()
	d.mu.Unlock()
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	d.workers[int(h.Sum32())%len(d.workers)] <- t
	return nil
}
func (d *dispatch) gauges() {
	d.metrics.Set("queue_records", d.flow, "input", float64(d.records))
	d.metrics.Set("queue_bytes", d.flow, "input", float64(d.bytes))
}
func (d *dispatch) barrier() {
	for _, ch := range d.workers {
		done := make(chan struct{})
		ch <- task{barrier: done}
		<-done
	}
}
func (d *dispatch) reset(scope string) {
	d.barrier()
	for _, ch := range d.workers {
		ch <- task{reset: true, scope: scope}
	}
	d.barrier()
}
func (d *dispatch) close() {
	for _, ch := range d.workers {
		close(ch)
	}
	d.wg.Wait()
}
