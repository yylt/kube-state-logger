package collector

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"kube-state-logger/internal/config"
	eventlogic "kube-state-logger/internal/event"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

// BenchmarkReplay runs the actual dispatch, projections, CEL, LRU and output.
// Set KSL_REPLAY_DELAY=1ms to simulate a slow sink; this is not an API benchmark.
func BenchmarkReplay(b *testing.B) {
	for _, reject := range []bool{false, true} {
		b.Run(fmt.Sprintf("reject99=%v", reject), func(b *testing.B) {
			c := config.Defaults()
			if reject {
				c.Node.CELs = []string{"new.spec.unschedulable == true"}
				c.Event.CELs = []string{"event.reason == 'Rare'"}
			}
			nf, ef, err := Validate(c)
			if err != nil {
				b.Fatal(err)
			}
			m := telemetry.New()
			var sink io.Writer = io.Discard
			if s := os.Getenv("KSL_REPLAY_DELAY"); s != "" {
				delay, e := time.ParseDuration(s)
				if e != nil {
					b.Fatal(e)
				}
				sink = slowSink{delay}
			}
			out, err := output.New(output.Options{Format: c.Output.Format, MaxRecordBytes: c.Output.MaxRecordBytes, NodeWeight: 4, EventWeight: 1, InternalMaxPending: 128, InternalRatePerSecond: 10, NodeQueue: output.QueueOptions{MaxRecords: c.Node.OutputQueue.MaxRecords, MaxBytes: c.Node.OutputQueue.MaxBytes}, EventQueue: output.QueueOptions{MaxRecords: c.Event.OutputQueue.MaxRecords, MaxBytes: c.Event.OutputQueue.MaxBytes}}, sink, io.Discard, m)
			if err != nil {
				b.Fatal(err)
			}
			go out.Run()
			p := &processors{cfg: c, nf: nf, ef: ef, out: out, metrics: m, budget: make(chan struct{}, 1)}
			for range c.Node.Workers {
				p.nodes = append(p.nodes, map[string]nodeState{})
			}
			for range c.Event.Workers {
				p.events = append(p.events, eventlogic.NewCache(c.Event.Cache.MaxEntries/c.Event.Workers, c.Event.Cache.MaxBytes/int64(c.Event.Workers)))
			}
			nd := newDispatch(c.Node.Workers, c.Node.InputQueue.MaxRecords, c.Node.InputQueue.MaxBytes, p.node)
			ed := newDispatch(c.Event.Workers, c.Event.InputQueue.MaxRecords, c.Event.InputQueue.MaxBytes, p.event)
			ctx := context.Background()
			for i := 0; i < 20000; i++ {
				n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-" + strconv.Itoa(i), UID: types.UID("node-" + strconv.Itoa(i)), ResourceVersion: "initial", Labels: map[string]string{"pool": "workers"}, Annotations: map[string]string{"example.io/source": "synthetic"}}}
				_ = accept(ctx, "node", nd, n, watch.Added, true, p)
			}
			nd.barrier()
			b.ReportAllocs()
			b.ResetTimer()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				uid := strconv.Itoa(i % 120000)
				e := &eventsv1.Event{ObjectMeta: metav1.ObjectMeta{Name: "event-" + uid, Namespace: "default", UID: types.UID(uid), ResourceVersion: strconv.Itoa(i)}, Type: "Normal", Reason: "Scheduled", Note: "synthetic workload", Regarding: corev1.ObjectReference{Kind: "Pod", Namespace: "default", Name: "sample"}, Series: &eventsv1.EventSeries{Count: int32(i/120000 + 1)}}
				if i%100 == 0 {
					e.Reason = "Rare"
				}
				_ = accept(ctx, "event", ed, e, watch.Modified, false, p)
				if i%10 == 0 {
					n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-" + strconv.Itoa(i%20000), UID: types.UID("node-" + strconv.Itoa(i%20000)), ResourceVersion: strconv.Itoa(i)}, Spec: corev1.NodeSpec{Unschedulable: i%1000 == 0}}
					_ = accept(ctx, "node", nd, n, watch.Modified, false, p)
				}
			}
			nd.close()
			ed.close()
			elapsed := time.Since(start)
			b.StopTimer()
			out.CloseAndDrain()
			b.ReportMetric(float64(b.N)/elapsed.Seconds(), "events/s")
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			b.ReportMetric(float64(mem.HeapAlloc), "heap-bytes")
		})
	}
}

type slowSink struct{ delay time.Duration }

func (s slowSink) Write(p []byte) (int, error) { time.Sleep(s.delay); return len(p), nil }
