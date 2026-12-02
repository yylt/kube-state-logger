package collector

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"kube-state-logger/internal/config"
	eventlogic "kube-state-logger/internal/event"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

func testProcessor(t *testing.T) (*processors, *output.Output, *bytes.Buffer) {
	t.Helper()
	c := config.Defaults()
	nf, ef, err := Validate(c)
	if err != nil {
		t.Fatal(err)
	}
	m := telemetry.New()
	b := &bytes.Buffer{}
	o, err := output.New(output.Options{Format: "json", MaxRecordBytes: 262144, NodeWeight: 4, EventWeight: 1, InternalMaxPending: 128, InternalRatePerSecond: 1000, NodeQueue: output.QueueOptions{MaxRecords: 100, MaxBytes: 1 << 20}, EventQueue: output.QueueOptions{MaxRecords: 100, MaxBytes: 1 << 20}}, b, &bytes.Buffer{}, m)
	if err != nil {
		t.Fatal(err)
	}
	p := &processors{cfg: c, nf: nf, ef: ef, out: o, metrics: m, budget: make(chan struct{}, 1), nodes: []map[string]nodeState{{}}, events: []*eventlogic.Cache{eventlogic.NewCache(10, 10000)}}
	return p, o, b
}
func TestBaselineAdvancesWhenFiltered(t *testing.T) {
	p, o, b := testProcessor(t)
	defer o.CloseAndDrain()
	p.cfg.Node.CELs = []string{"new.spec.unschedulable == false"}
	p.nf, _, _ = Validate(p.cfg)
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "u", ResourceVersion: "a"}}
	p.node(0, task{object: n, typ: watch.Added, at: time.Now()})
	n = n.DeepCopy()
	n.ResourceVersion = "b"
	n.Spec.Unschedulable = true
	p.node(0, task{object: n, typ: watch.Modified, at: time.Now()})
	if !p.nodes[0]["u"].state["spec"].(map[string]any)["unschedulable"].(bool) {
		t.Fatal("rejected update did not advance baseline")
	}
	p.node(0, task{object: n, typ: watch.Deleted, at: time.Now()})
	if len(p.nodes[0]) != 0 {
		t.Fatal("same RV delete ignored")
	}
	_ = b
}
func TestQueueBudgetAndBarrier(t *testing.T) {
	entered := make(chan int, 10)
	release := make(chan struct{})
	d := newDispatch(1, 1, 10, func(i int, v task) { entered <- int(v.size); <-release })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if e := d.submit(ctx, "u", task{size: 20}); e != nil {
		t.Fatal(e)
	}
	<-entered
	done := make(chan error, 1)
	go func() { done <- d.submit(ctx, "u", task{size: 1}) }()
	select {
	case <-done:
		t.Fatal("budget not enforced")
	case <-time.After(10 * time.Millisecond):
	}
	release <- struct{}{}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	<-entered
	release <- struct{}{}
	d.barrier()
	d.close()
}

// A real HTTP transport fixture exercises collection RV, pagination, bookmark,
// resumable EOF and explicit 410 relist; fake clientsets cannot model these.
func TestHTTPListWatchRecovery(t *testing.T) {
	p, o, b := testProcessor(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	lists, watches := 0, 0
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") != "true" {
			lists++
			cont := r.URL.Query().Get("continue")
			if lists == 1 && cont == "" {
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"NodeList","metadata":{"resourceVersion":"list-a","continue":"page2"},"items":[{"metadata":{"name":"n","uid":"u","resourceVersion":"obj-a"}}]}`)
			} else if cont == "page2" {
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"NodeList","metadata":{"resourceVersion":"list-a"},"items":[]}`)
			} else {
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"NodeList","metadata":{"resourceVersion":"list-b"},"items":[{"metadata":{"name":"n","uid":"u","resourceVersion":"obj-z"},"spec":{"unschedulable":true}}]}`)
			}
			return
		}
		watches++
		cursors = append(cursors, r.URL.Query().Get("resourceVersion"))
		switch watches {
		case 1:
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"apiVersion":"v1","kind":"Node","metadata":{"name":"n","uid":"u","resourceVersion":"obj-b"},"spec":{"unschedulable":true}}}`)
			fmt.Fprintln(w, `{"type":"BOOKMARK","object":{"apiVersion":"v1","kind":"Node","metadata":{"resourceVersion":"bookmark-rv"}}}`)
		case 2:
			fmt.Fprintln(w, `{"type":"ERROR","object":{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Expired","code":410}}`)
		default:
			cancel()
			fmt.Fprint(w, "")
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	nodes := client.CoreV1().Nodes()
	d := newDispatch(1, 10, 1<<20, p.node)
	status := &streamStatus{states: map[string]bool{}, metrics: p.metrics}
	runStream(ctx, source{flow: "node", list: func(c context.Context, opt metav1.ListOptions) (runtime.Object, error) { return nodes.List(c, opt) }, watch: nodes.Watch}, d, p, status, "startup")
	d.close()
	o.CloseAndDrain()
	if len(cursors) < 3 || cursors[0] != "list-a" || cursors[1] != "bookmark-rv" || cursors[2] != "list-b" {
		t.Fatalf("cursors=%v", cursors)
	}
	if !strings.Contains(b.String(), `"kind":"internal.gap"`) {
		t.Fatal(b.String())
	}
	if n := strings.Count(b.String(), `"kind":"node.diff"`); n != 1 {
		t.Fatalf("cross-gap diff or missing update: %d %s", n, b.String())
	}
}
func TestBudgetDegradesWithoutEviction(t *testing.T) {
	p, o, _ := testProcessor(t)
	defer o.CloseAndDrain()
	p.cfg.Node.BaselineMaxBytes = 1
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "u", ResourceVersion: "1"}}
	p.node(0, task{object: n, typ: watch.Added, at: time.Now()})
	if !p.degraded.Load() || len(p.nodes[0]) != 0 || p.nodeBytes.Load() != 0 {
		t.Fatal("budget did not degrade safely")
	}
	select {
	case <-p.budget:
	default:
		t.Fatal("stream not notified")
	}
	p.node(0, task{reset: true})
	if p.degraded.Load() {
		t.Fatal("reset did not clear degraded")
	}
}
func TestMultiNamespaceBaseline(t *testing.T) {
	m := telemetry.New()
	s := &streamStatus{metrics: m, states: map[string]bool{"event/a": false, "event/b": false}}
	s.baseline("event", "a", true)
	if s.baselines["event/b"] {
		t.Fatal("unlisted namespace marked ready")
	}
	s.baseline("event", "b", true)
	s.baseline("event", "a", false)
	if s.baselines["event/a"] {
		t.Fatal("gap did not invalidate namespace")
	}
}
func TestUIDOrdering(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	d := newDispatch(4, 100, 10000, func(_ int, v task) {
		n := v.object.(*corev1.Node)
		mu.Lock()
		defer mu.Unlock()
		want := seen[string(n.UID)] + 1
		if n.Generation != int64(want) {
			t.Errorf("out of order")
		}
		seen[string(n.UID)] = want
	})
	for j := 1; j <= 30; j++ {
		for _, uid := range []string{"a", "b", "c"} {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Generation: int64(j)}}
			_ = d.submit(context.Background(), uid, task{object: n, size: 1})
		}
	}
	d.close()
}
