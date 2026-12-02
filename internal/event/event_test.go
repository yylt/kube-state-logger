package event

import (
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"strings"
	"sync"
	"testing"
)

func fixture() *eventsv1.Event {
	return &eventsv1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "events-ns", ResourceVersion: "rv"}, Type: "Warning", Reason: "Failed", Note: "message", Regarding: corev1.ObjectReference{Kind: "Pod", Namespace: "regarding-ns", UID: "pod-uid"}}
}
func TestCountAndFingerprint(t *testing.T) {
	for _, tc := range []struct {
		deprecated int32
		series     *eventsv1.EventSeries
		want       int64
		bad        bool
	}{{0, nil, 1, false}, {3, nil, 3, false}, {3, &eventsv1.EventSeries{Count: 10}, 10, false}, {0, &eventsv1.EventSeries{Count: 0}, 0, false}, {-1, nil, 0, true}, {1, &eventsv1.EventSeries{Count: -1}, 0, true}} {
		e := fixture()
		e.DeprecatedCount = tc.deprecated
		e.Series = tc.series
		_, n, _, err := Normalize(e)
		if (err != nil) != tc.bad || (!tc.bad && n != tc.want) {
			t.Fatalf("count %+v -> %d %v", tc, n, err)
		}
	}
	a := fixture()
	m, _, hash, err := Normalize(a)
	if err != nil {
		t.Fatal(err)
	}
	if m["message"] != "message" || m["regarding"].(map[string]any)["namespace"] != "regarding-ns" {
		t.Fatal(m)
	}
	b := a.DeepCopy()
	b.ResourceVersion = "other"
	b.Labels = map[string]string{"noise": "yes"}
	b.EventTime = metav1.NowMicro()
	b.Series = &eventsv1.EventSeries{Count: 99, LastObservedTime: metav1.NowMicro()}
	_, _, next, _ := Normalize(b)
	if hash != next {
		t.Fatal("time/count/metadata changed content hash")
	}
	b.Note = "new"
	_, _, next, _ = Normalize(b)
	if hash == next {
		t.Fatal("message not fingerprinted")
	}
	for i := 0; i < 50; i++ {
		_, _, h, _ := Normalize(a)
		if hash != h {
			t.Fatal("unstable hash")
		}
	}
}
func TestCompare(t *testing.T) {
	old := State{RV: "a", Count: 3}
	next := State{RV: "b", Count: 10}
	for _, tc := range []struct {
		name, op  string
		exists    bool
		old, next State
		emit      bool
		delta     *int64
		reason    string
	}{{"increase", "update", true, old, next, true, ptr(7), ""}, {"initial", "initial", true, old, next, true, nil, "initial_list"}, {"first", "add", false, old, next, true, nil, "first_observation"}, {"miss", "update", false, old, next, true, nil, "cache_miss"}, {"reset", "update", true, next, old, true, nil, "count_reset"}, {"same RV", "update", true, old, State{RV: "a", Count: 10}, false, nil, ""}, {"noise", "update", true, old, State{RV: "b", Count: 3}, false, nil, ""}, {"content", "update", true, old, State{RV: "b", Count: 3, Fingerprint: [32]byte{1}}, true, ptr(0), ""}} {
		t.Run(tc.name, func(t *testing.T) {
			emit, d, r := Compare(tc.old, tc.exists, tc.next, tc.op)
			if emit != tc.emit || r != tc.reason || (d == nil) != (tc.delta == nil) || (d != nil && *d != *tc.delta) {
				t.Fatalf("got %v %v %s", emit, d, r)
			}
		})
	}
}
func ptr(v int64) *int64 { return &v }
func TestCacheBoundsRecencyAndNamespace(t *testing.T) {
	c := NewCache(2, 10000)
	c.Put("a", State{Namespace: "one"})
	c.Put("b", State{Namespace: "two"})
	c.Get("a")
	n, ok := c.Put("c", State{Namespace: "one"})
	if n != 1 || !ok {
		t.Fatal(n, ok)
	}
	if _, ok := c.Get("b"); ok {
		t.Fatal("wrong eviction")
	}
	c.ClearNamespace("one")
	if c.Len() != 0 || c.Bytes() != 0 {
		t.Fatal("namespace clear accounting")
	}
	c.Put("a", State{})
	c.Delete("a")
	c.Delete("a")
	if c.Bytes() != 0 {
		t.Fatal("delete accounting")
	}
	c.Put("a", State{})
	c.Clear()
	if c.Len() != 0 || c.Bytes() != 0 {
		t.Fatal("clear")
	}
	c = NewCache(10, 400)
	for _, uid := range []string{"a", "b", "c"} {
		c.Put(uid, State{})
	}
	if c.Len() != 2 || c.Bytes() > 400 {
		t.Fatal("byte budget", c.Len(), c.Bytes())
	}
	_, ok = c.Put("a", State{RV: strings.Repeat("x", 1000)})
	if ok {
		t.Fatal("oversize retained")
	}
	if _, ok = c.Get("a"); ok {
		t.Fatal("stale oversized baseline retained")
	}
}
func TestCacheLenNamespace(t *testing.T) {
	c := NewCache(3, 10000)
	c.Put("a", State{Namespace: "one"})
	c.Put("b", State{Namespace: "two"})
	c.Put("c", State{Namespace: "one"})
	if c.LenNamespace("") != 3 || c.LenNamespace("one") != 2 || c.LenNamespace("two") != 1 || c.LenNamespace("missing") != 0 {
		t.Fatal("incorrect scope counts")
	}
	c.Put("d", State{Namespace: "two"})
	if _, ok := c.Get("a"); ok {
		t.Fatal("namespace inspection changed LRU recency")
	}
	c.ClearNamespace("one")
	if c.LenNamespace("one") != 0 || c.LenNamespace("two") != 2 || c.LenNamespace("") != c.Len() {
		t.Fatal("scope counts after eviction and clear")
	}
	c.Clear()
	if c.LenNamespace("") != 0 {
		t.Fatal("cleared cache not empty")
	}
}
func TestCacheConcurrent(t *testing.T) {
	c := NewCache(100, 10000)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Go(func() {
			for j := 0; j < 100; j++ {
				c.Put("uid", State{Count: int64(j)})
				c.Get("uid")
				c.Len()
				c.LenNamespace("one")
				c.LenNamespace("")
				c.Bytes()
				c.Delete("uid")
			}
		})
	}
	wg.Wait()
}
