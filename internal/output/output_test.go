package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"kube-state-logger/internal/telemetry"
)

func TestEncoding(t *testing.T) {
	record := Record{"timestamp": "fixed", "kind": "node.diff", "object": Record{"uid": "x", "name": "n"}, "z": nil, "a": "line\n\"\\\t\x00雪"}
	for _, format := range []string{"json", "txt"} {
		line, err := Encode(format, record, 4096)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(line, []byte("\n")) != 1 {
			t.Fatalf("not single line: %q", line)
		}
		for i := 0; i < 20; i++ {
			next, _ := Encode(format, record, 4096)
			if !bytes.Equal(line, next) {
				t.Fatal("unstable ordering")
			}
		}
		if _, err := Encode(format, record, len(line)); err != nil {
			t.Fatal("exact boundary", err)
		}
		if _, err := Encode(format, record, len(line)-1); !errors.Is(err, errOversize) {
			t.Fatal("expected oversize", err)
		}
		if format == "json" {
			var got Record
			if err := json.Unmarshal(line, &got); err != nil {
				t.Fatal(err)
			}
			if got["a"] != record["a"] {
				t.Fatal("escaping", got)
			}
		} else if !bytes.HasPrefix(line, []byte(`timestamp="fixed" kind="node.diff" object=`)) {
			t.Fatalf("public field ordering: %s", line)
		}
	}
}
func TestHugeStringStopsEarly(t *testing.T) {
	huge := strings.Repeat("雪\n", 1<<20)
	for _, format := range []string{"json", "txt"} {
		alloc := testing.AllocsPerRun(5, func() {
			_, err := Encode(format, Record{"message": huge}, 128)
			if !errors.Is(err, errOversize) {
				panic(err)
			}
		})
		if alloc > 200 {
			t.Fatalf("unexpected allocations %.0f", alloc)
		}
	}
}
func TestWeightedQueuesAndLimits(t *testing.T) {
	var out bytes.Buffer
	o, err := New(Options{NodeQueue: QueueOptions{8, 4096}, EventQueue: QueueOptions{2, 4096}}, &out, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if !o.Emit("node", Record{"kind": "node.diff", "n": i}) {
			t.Fatal("node queue")
		}
	}
	for i := 0; i < 2; i++ {
		if !o.Emit("event", Record{"kind": "event", "n": i}) {
			t.Fatal("event queue")
		}
	}
	o.CloseAndDrain()
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 10 {
		t.Fatal(len(lines))
	}
	for i, line := range lines {
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		event := i == 4 || i == 9
		if (r["kind"] == "event") != event {
			t.Fatalf("scheduling at %d: %s", i, line)
		}
	}
}

type blockedWriter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	bytes.Buffer
}

func (b *blockedWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.Buffer.Write(p)
}
func TestBlockedWritersBoundedAndNonblocking(t *testing.T) {
	b := &blockedWriter{entered: make(chan struct{}), release: make(chan struct{})}
	d := &blockedWriter{entered: make(chan struct{}), release: make(chan struct{})}
	o, err := New(Options{MaxRecordBytes: 1024, NodeQueue: QueueOptions{2, 2048}, EventQueue: QueueOptions{3, 3072}, InternalMaxPending: 4}, b, d, telemetry.New())
	if err != nil {
		t.Fatal(err)
	}
	go o.Run()
	o.Emit("node", Record{"kind": "node.diff"})
	o.Diagnostic("error", "first")
	<-b.entered
	<-d.entered
	emitted := make(chan struct{})
	go func() {
		for i := 0; i < 2000; i++ {
			o.Emit("node", Record{"kind": "node.diff"})
			o.Emit("event", Record{"kind": "event"})
			o.Marker("node", "gap", string(rune(i)), nil)
			o.Diagnostic("error", "blocked")
		}
		close(emitted)
	}()
	select {
	case <-emitted:
	case <-time.After(3 * time.Second):
		t.Fatal("producer blocked")
	}
	o.mu.Lock()
	if len(o.queues[0].records) != 2 || len(o.queues[1].records) != 3 || len(o.markers) > 4 || len(o.diagnostics) > 64 {
		t.Error("unbounded queue")
	}
	o.mu.Unlock()
	drained := make(chan struct{})
	go func() { o.CloseAndDrain(); close(drained) }()
	select {
	case <-drained:
		t.Fatal("blocked writer unexpectedly drained")
	case <-time.After(20 * time.Millisecond):
	}
	close(b.release)
	close(d.release)
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("failed to drain")
	}
}
func TestByteLimitAndOversizeMarker(t *testing.T) {
	var b bytes.Buffer
	o, _ := New(Options{MaxRecordBytes: 512, NodeQueue: QueueOptions{10, 100}}, &b, nil, nil)
	if o.Emit("node", Record{"kind": "node.add", "message": strings.Repeat("x", 200)}) {
		t.Fatal("byte bound")
	}
	if o.Emit("event", Record{"kind": "event", "message": strings.Repeat("x", 10000)}) {
		t.Fatal("size bound")
	}
	o.CloseAndDrain()
	if !strings.Contains(b.String(), "internal.loss") || !strings.Contains(b.String(), "internal.oversize") || !strings.Contains(b.String(), "encodedBytesLowerBound") {
		t.Fatal(b.String())
	}
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if len(line)+1 > 512 {
			t.Fatal("marker too large")
		}
	}
}

type failWriter struct{}

func (failWriter) Write(p []byte) (int, error) { return 0, errors.New("broken pipe") }
func TestMarkerNamespaceCoalescingAndGlobalLimit(t *testing.T) {
	var b bytes.Buffer
	o, err := New(Options{InternalMaxPending: 2}, &b, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	o.Marker("event", "gap", "expired", Record{"namespace": "a", "lastResourceVersion": "old"})
	o.Marker("event", "gap", "expired", Record{"namespace": "b", "lastResourceVersion": "b-rv"})
	o.Marker("event", "gap", "expired", Record{"namespace": "a", "lastResourceVersion": "new"})
	// The limit is global, not a separate budget per namespace.
	o.Marker("event", "gap", "expired", Record{"namespace": "c", "lastResourceVersion": "c-rv"})
	o.mu.Lock()
	pending := len(o.markers)
	o.mu.Unlock()
	if pending != 2 {
		t.Fatalf("pending markers = %d", pending)
	}
	o.CloseAndDrain()
	found := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r["flow"] != "event" || r["reason"] != "expired" || r["kind"] != "internal.gap" {
			t.Fatalf("changed marker contract: %v", r)
		}
		found[r["namespace"].(string)] = r["lastResourceVersion"].(string)
	}
	if len(found) != 2 || found["a"] != "new" || found["b"] != "b-rv" {
		t.Fatalf("namespace coalescing: %v", found)
	}
}

func TestWriterFailureDoesNotRecurse(t *testing.T) {
	m := telemetry.New()
	o, _ := New(Options{}, failWriter{}, failWriter{}, m)
	o.Emit("node", Record{"kind": "node.add"})
	o.Marker("node", "gap", "expired", nil)
	o.Diagnostic("error", "oops")
	o.CloseAndDrain()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.markers) != 0 {
		t.Fatal("recursive markers")
	}
}
