package filter

import (
	"sync"
	"testing"
)

func compile(t *testing.T, flow string, rules ...string) *Filter {
	t.Helper()
	f, e := Compile(flow, rules, 16384)
	if e != nil {
		t.Fatal(e)
	}
	return f
}
func TestCompileContracts(t *testing.T) {
	for _, tc := range []struct {
		flow  string
		rules []string
		max   int
	}{{"bad", nil, 100}, {"node", []string{""}, 100}, {"node", []string{"  "}, 100}, {"node", []string{"true", "noSuchVariable"}, 100}, {"node", []string{"123"}, 100}, {"node", []string{"changed('/a~2')"}, 100}, {"node", []string{"changed('not-pointer')"}, 100}, {"event", []string{"changed('/a')"}, 100}, {"node", []string{"true"}, 3}, {"node", nil, 0}} {
		if _, e := Compile(tc.flow, tc.rules, tc.max); e == nil {
			t.Errorf("accepted %+v", tc)
		}
	}
	for _, flow := range []string{"node", "event"} {
		if ok, n := compile(t, flow).Eval(nil); !ok || n != 0 {
			t.Fatal("empty list")
		}
	}
}
func TestORRuntimeErrorsAndShortCircuit(t *testing.T) {
	vars := map[string]any{"event": map[string]any{"type": "Warning"}, "delta": int64(10)}
	f := compile(t, "event", "event.missing == 'x'", "event.type == 'Warning' && delta >= 10", "event.anotherMissing == 1")
	if ok, n := f.Eval(vars); !ok || n != 1 {
		t.Fatal(ok, n)
	}
	f = compile(t, "event", "event.type == 'Normal'", "event.missing == 1")
	if ok, n := f.Eval(vars); ok || n != 1 {
		t.Fatal(ok, n)
	}
	f = compile(t, "event", "delta != null && delta >= 10")
	if ok, n := f.Eval(map[string]any{"delta": nil}); ok || n != 0 {
		t.Fatal(ok, n)
	}
}
func TestChangedPointerContracts(t *testing.T) {
	for _, tc := range []struct {
		path   string
		paths  []string
		want   bool
		errors int
	}{{"/spec/a", []string{"/spec/a/x"}, true, 0}, {"/spec/a", []string{"/spec/abc"}, false, 0}, {"/spec/a", []string{"/spec"}, false, 0}, {"", []string{"/spec/a"}, true, 0}, {"", nil, false, 0}, {"/any/path", []string{""}, true, 0}, {"/any", []string{}, false, 0}, {"/a~1b", []string{"/a~1b/c~0d"}, true, 0}, {"bad", []string{""}, false, 1}, {"/a~", []string{"/a"}, false, 1}} {
		f := compile(t, "node", "changed(object.path)")
		ok, n := f.Eval(map[string]any{"object": map[string]any{"path": tc.path}, "changedPaths": tc.paths})
		if ok != tc.want || n != tc.errors {
			t.Errorf("%+v got %v,%d", tc, ok, n)
		}
	}
}
func TestNodeOperationsAndPresence(t *testing.T) {
	f := compile(t, "node", "changed('/spec/a') && (op == 'add' || op == 'delete')")
	for _, op := range []string{"add", "delete"} {
		ok, n := f.Eval(map[string]any{"op": op, "old": nil, "new": nil, "changedPaths": []string{""}})
		if !ok || n != 0 {
			t.Fatal(op, ok, n)
		}
	}
	ok, n := f.Eval(map[string]any{"op": "snapshot", "old": nil, "new": map[string]any{}, "changedPaths": []string{}})
	if ok || n != 0 {
		t.Fatal(ok, n)
	}
	f = compile(t, "node", "old == null && has(new.metadata.labels) && new.metadata.labels['x'] == 'yes'")
	ok, n = f.Eval(map[string]any{"old": nil, "new": map[string]any{"metadata": map[string]any{"labels": map[string]any{"x": "yes"}}}})
	if !ok || n != 0 {
		t.Fatal(ok, n)
	}
}
func TestConcurrentIndependentActivations(t *testing.T) {
	f := compile(t, "node", "op == 'update' && changed(object.path)")
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		i := i
		wg.Go(func() {
			for j := 0; j < 100; j++ {
				want := i%2 == 0
				path := "/a"
				if !want {
					path = "/b"
				}
				ok, n := f.Eval(map[string]any{"op": "update", "object": map[string]any{"path": path}, "changedPaths": []string{"/a/child"}})
				if ok != want || n != 0 {
					t.Errorf("cross-record contamination: %v,%d", ok, n)
					return
				}
			}
		})
	}
	wg.Wait()
}
