// Package output provides independent bounded flow queues and one stdout writer.
package output

import (
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"kube-state-logger/internal/telemetry"
)

type Record map[string]any
type QueueOptions struct {
	MaxRecords int
	MaxBytes   int64
}
type Options struct {
	Format                                    string
	MaxRecordBytes                            int
	NodeWeight, EventWeight                   int
	InternalMaxPending, InternalRatePerSecond int
	NodeQueue, EventQueue                     QueueOptions
}
type queue struct {
	records [][]byte
	bytes   int64
	limits  QueueOptions
}
type pending struct {
	line         []byte
	loss         uint64
	from, to     string
	flow, reason string
}
type Output struct {
	opts            Options
	stdout, stderr  io.Writer
	metrics         *telemetry.Metrics
	mu              sync.Mutex
	queues          [2]queue
	markers         map[string]*pending
	diagnostics     [][]byte
	closed          bool
	wake            chan struct{}
	diagWake        chan struct{}
	done            chan struct{}
	diagDone        chan struct{}
	once            sync.Once
	turn, remaining int
}

func New(opts Options, stdout, stderr io.Writer, t *telemetry.Metrics) (*Output, error) {
	if opts.Format == "" {
		opts.Format = "json"
	}
	if opts.MaxRecordBytes == 0 {
		opts.MaxRecordBytes = 262144
	}
	if opts.NodeWeight == 0 {
		opts.NodeWeight = 4
	}
	if opts.EventWeight == 0 {
		opts.EventWeight = 1
	}
	if opts.InternalMaxPending == 0 {
		opts.InternalMaxPending = 128
	}
	if opts.InternalRatePerSecond == 0 {
		opts.InternalRatePerSecond = 10
	}
	if opts.NodeQueue == (QueueOptions{}) {
		opts.NodeQueue = QueueOptions{4096, 33554432}
	}
	if opts.EventQueue == (QueueOptions{}) {
		opts.EventQueue = QueueOptions{8192, 33554432}
	}
	if opts.Format != "json" && opts.Format != "txt" || opts.MaxRecordBytes < 1 || opts.NodeWeight < 1 || opts.EventWeight < 1 || opts.InternalMaxPending < 1 || opts.InternalRatePerSecond < 1 || opts.NodeQueue.MaxRecords < 1 || opts.NodeQueue.MaxBytes < 1 || opts.EventQueue.MaxRecords < 1 || opts.EventQueue.MaxBytes < 1 {
		return nil, errors.New("invalid output options")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	return &Output{opts: opts, stdout: stdout, stderr: stderr, metrics: t, queues: [2]queue{{limits: opts.NodeQueue}, {limits: opts.EventQueue}}, markers: map[string]*pending{}, wake: make(chan struct{}, 1), diagWake: make(chan struct{}, 1), done: make(chan struct{}), diagDone: make(chan struct{}), remaining: opts.NodeWeight}, nil
}
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
func copyRecord(r Record) Record {
	c := make(Record, len(r)+1)
	for k, v := range r {
		c[k] = v
	}
	if _, ok := c["timestamp"]; !ok {
		c["timestamp"] = now()
	}
	return c
}
func flowIndex(flow string) int {
	if flow == "node" {
		return 0
	}
	return 1
}

// Emit serializes on the caller, but never waits for a writer or queue space.
// Callers must not mutate a record until Emit returns.
func (o *Output) Emit(flow string, record Record) bool {
	if flow != "node" && flow != "event" {
		o.metrics.Count("output_dropped_total", flow, "encode_error")
		return false
	}
	if len(record) > o.opts.MaxRecordBytes {
		o.metrics.Count("oversize_total", flow, "")
		o.Marker(flow, "oversize", "oversize", Record{"maxBytes": o.opts.MaxRecordBytes, "encodedBytesLowerBound": o.opts.MaxRecordBytes + 1})
		return false
	}
	r := copyRecord(record)
	line, err := Encode(o.opts.Format, r, o.opts.MaxRecordBytes)
	if err != nil {
		if errors.Is(err, errOversize) {
			o.metrics.Count("oversize_total", flow, "")
			o.Marker(flow, "oversize", "oversize", Record{"recordKind": r["kind"], "object": r["object"], "maxBytes": o.opts.MaxRecordBytes, "encodedBytesLowerBound": o.opts.MaxRecordBytes + 1})
		} else {
			o.metrics.Count("output_dropped_total", flow, "encode_error")
			o.Diagnostic("encode_error", err.Error())
		}
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		o.metrics.Count("output_dropped_total", flow, "closed")
		return false
	}
	q := &o.queues[flowIndex(flow)]
	if len(q.records) >= q.limits.MaxRecords || int64(len(line)) > q.limits.MaxBytes-q.bytes {
		o.metrics.Count("output_dropped_total", flow, "queue_full")
		o.lossLocked(flow, "queue_full", r["timestamp"])
		return false
	}
	q.records = append(q.records, line)
	q.bytes += int64(len(line))
	o.queueMetrics(flow, q)
	signal(o.wake)
	return true
}
func (o *Output) queueMetrics(flow string, q *queue) {
	o.metrics.Set("queue_records", flow, "output", float64(len(q.records)))
	o.metrics.Set("queue_bytes", flow, "output", float64(q.bytes))
}
func (o *Output) lossLocked(flow, reason string, t any) {
	key := flow + "/loss/" + reason
	p := o.markers[key]
	stamp, ok := t.(string)
	if !ok {
		stamp = now()
	}
	if p == nil {
		if len(o.markers) >= o.opts.InternalMaxPending {
			o.metrics.Count("internal_dropped_total", flow, "pending_full")
			return
		}
		p = &pending{flow: flow, reason: reason, from: stamp}
		o.markers[key] = p
	}
	p.loss++
	p.to = stamp
	signal(o.wake)
}

// Marker coalesces equal flow/kind/reason/namespace keys; latest fields win. Serialized
// bytes, never the caller's maps or object references, are retained.
func (o *Output) Marker(flow, kind, reason string, fields Record) {
	kind = strings.TrimPrefix(kind, "internal.")
	if len(fields) > o.opts.MaxRecordBytes {
		o.metrics.Count("internal_dropped_total", flow, "oversize")
		return
	}
	r := copyRecord(fields)
	r["kind"] = "internal." + kind
	r["flow"] = flow
	r["reason"] = reason
	line, err := Encode(o.opts.Format, r, o.opts.MaxRecordBytes)
	if err != nil {
		o.metrics.Count("internal_dropped_total", flow, "oversize")
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	namespace, _ := fields["namespace"].(string)
	key := flow + "/" + kind + "/" + reason + "\x00" + namespace
	if _, ok := o.markers[key]; !ok && len(o.markers) >= o.opts.InternalMaxPending {
		o.metrics.Count("internal_dropped_total", flow, "pending_full")
		return
	}
	o.markers[key] = &pending{line: line}
	signal(o.wake)
}

// Diagnostic has a fixed 64-line queue; its writer and rate limit are separate
// from stdout. Messages are encoded with the same hard per-line limit.
func (o *Output) Diagnostic(reason, message string) {
	line, err := Encode(o.opts.Format, Record{"timestamp": now(), "kind": "diagnostic", "reason": reason, "message": message}, o.opts.MaxRecordBytes)
	if err != nil {
		o.metrics.Count("diagnostic_dropped_total", "stderr", "oversize")
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	if len(o.diagnostics) >= 64 {
		o.metrics.Count("diagnostic_dropped_total", "stderr", "queue_full")
		return
	}
	o.diagnostics = append(o.diagnostics, line)
	signal(o.diagWake)
}
func writeLine(w io.Writer, b []byte) error {
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}
func (o *Output) takeBusinessLocked() ([]byte, string) {
	for tries := 0; tries < 2; tries++ {
		idx := o.turn
		q := &o.queues[idx]
		if len(q.records) > 0 {
			line := q.records[0]
			q.records[0] = nil
			q.records = q.records[1:]
			q.bytes -= int64(len(line))
			flow := "node"
			if idx == 1 {
				flow = "event"
			}
			o.queueMetrics(flow, q)
			o.remaining--
			if o.remaining == 0 {
				o.switchTurn()
			}
			return line, flow
		}
		o.switchTurn()
	}
	return nil, ""
}
func (o *Output) switchTurn() {
	o.turn = 1 - o.turn
	if o.turn == 0 {
		o.remaining = o.opts.NodeWeight
	} else {
		o.remaining = o.opts.EventWeight
	}
}

// Run is blocking and idempotent; CloseAndDrain starts it when necessary.
func (o *Output) Run() { o.once.Do(func() { go o.runDiagnostics(); o.run() }); <-o.done }
func (o *Output) run() {
	defer close(o.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	tokens := o.opts.InternalRatePerSecond
	refill := time.Now().Add(time.Second)
	for {
		if !time.Now().Before(refill) {
			tokens = o.opts.InternalRatePerSecond
			refill = time.Now().Add(time.Second)
		}
		o.mu.Lock()
		var line []byte
		flow := "internal"
		if tokens > 0 {
			for key, p := range o.markers {
				delete(o.markers, key)
				tokens--
				line = p.line
				if p.loss > 0 {
					line, _ = Encode(o.opts.Format, Record{"timestamp": now(), "kind": "internal.loss", "flow": p.flow, "reason": p.reason, "droppedRecords": p.loss, "from": p.from, "to": p.to}, o.opts.MaxRecordBytes)
					if line == nil {
						o.metrics.Count("internal_dropped_total", p.flow, "oversize")
					}
				}
				break
			}
		}
		if line == nil {
			line, flow = o.takeBusinessLocked()
		}
		done := o.closed && len(o.markers) == 0 && len(o.queues[0].records) == 0 && len(o.queues[1].records) == 0
		o.mu.Unlock()
		if line != nil {
			if err := writeLine(o.stdout, line); err != nil {
				o.metrics.Count("writer_errors_total", flow, "write_error")
				if flow != "internal" {
					o.metrics.Count("output_dropped_total", flow, "write_error")
					o.mu.Lock()
					o.lossLocked(flow, "write_error", now())
					o.mu.Unlock()
				}
			} else {
				o.metrics.Count("output_written_total", flow, "")
			}
			continue
		}
		if done {
			return
		}
		select {
		case <-o.wake:
		case <-ticker.C:
			tokens = o.opts.InternalRatePerSecond
		}
	}
}
func (o *Output) runDiagnostics() {
	defer close(o.diagDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	tokens := 10
	refill := time.Now().Add(time.Second)
	for {
		if !time.Now().Before(refill) {
			tokens = 10
			refill = time.Now().Add(time.Second)
		}
		o.mu.Lock()
		var line []byte
		if tokens > 0 && len(o.diagnostics) > 0 {
			line = o.diagnostics[0]
			o.diagnostics[0] = nil
			o.diagnostics = o.diagnostics[1:]
			tokens--
		}
		done := o.closed && len(o.diagnostics) == 0
		o.mu.Unlock()
		if line != nil {
			if err := writeLine(o.stderr, line); err != nil {
				o.metrics.Count("writer_errors_total", "stderr", "write_error")
			}
			continue
		}
		if done {
			return
		}
		select {
		case <-o.diagWake:
		case <-ticker.C:
			tokens = 10
		}
	}
}

// CloseAndDrain accepts no new records and waits without a deadline. A blocked
// io.Writer cannot be cancelled; the process supervisor owns that boundary.
func (o *Output) CloseAndDrain() {
	start := time.Now()
	o.metrics.Set("draining", "", "", 1)
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
	signal(o.wake)
	signal(o.diagWake)
	o.Run()
	<-o.diagDone
	o.metrics.Set("drain_duration_seconds", "", "", time.Since(start).Seconds())
	o.metrics.Set("draining", "", "", 0)
}
