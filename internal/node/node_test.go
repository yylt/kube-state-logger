package node

import (
	"encoding/json"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"kube-state-logger/internal/filter"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fixture() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "uid", Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"example.io/a~b": "v"}}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule, Value: "v"}, {Key: "b", Effect: corev1.TaintEffectNoExecute}}, PodCIDRs: []string{"10.1.0.0/24", "10.2.0.0/24"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Unix(100, 0))}, {Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse}}, Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}, {Type: corev1.NodeHostName, Address: "n"}}, Capacity: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}}}
}
func project(t *testing.T, n *corev1.Node, fields []string) map[string]any {
	t.Helper()
	m, e := Project(n, fields)
	if e != nil {
		t.Fatal(e)
	}
	return m
}
func TestCanonicalProjection(t *testing.T) {
	a := fixture()
	b := a.DeepCopy()
	b.ResourceVersion = "opaque"
	b.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "noise"}}
	b.Status.Conditions[0].LastHeartbeatTime = metav1.Now()
	b.Status.Conditions[0], b.Status.Conditions[1] = b.Status.Conditions[1], b.Status.Conditions[0]
	b.Spec.Taints[0], b.Spec.Taints[1] = b.Spec.Taints[1], b.Spec.Taints[0]
	b.Spec.PodCIDRs[0], b.Spec.PodCIDRs[1] = b.Spec.PodCIDRs[1], b.Spec.PodCIDRs[0]
	b.Status.Addresses[0], b.Status.Addresses[1] = b.Status.Addresses[1], b.Status.Addresses[0]
	b.Status.Capacity[corev1.ResourceCPU] = resource.MustParse("1000m")
	b.Status.Capacity[corev1.ResourceMemory] = resource.MustParse("1073741824")
	if d := Diff(project(t, a, nil), project(t, b, nil)); len(d) != 0 {
		t.Fatalf("noise produced diff: %+v", d)
	}
	b.Status.Conditions[1].LastTransitionTime = metav1.Now()
	d := Diff(project(t, a, nil), project(t, b, nil))
	if len(d) != 1 || d[0].Path != "/status/conditions/Ready/lastTransitionTime" {
		t.Fatalf("transition diff: %+v", d)
	}
}
func TestFieldsAndDetachment(t *testing.T) {
	n := fixture()
	m := project(t, n, []string{"/metadata/labels", "/spec/unschedulable"})
	n.Labels["a"] = "changed"
	if m["metadata"].(map[string]any)["labels"].(map[string]any)["a"] != "b" {
		t.Fatal("projection aliases input")
	}
	if strings.Contains(string(mustJSON(t, m)), "annotations") {
		t.Fatal("excluded annotations present")
	}
	for _, s := range []string{"", "/metadata", "/metadata/labels/a", "/status/conditions/0", "/spec/taints/0", "/wat", "spec"} {
		if ValidateFields([]string{s}) == nil {
			t.Errorf("accepted %q", s)
		}
	}
	if ValidateFields([]string{"/spec/taints", "/status/images"}) != nil {
		t.Fatal("supported fields rejected")
	}
}
func TestMalformedSets(t *testing.T) {
	for _, which := range []string{"conditions", "taints", "addresses", "podCIDRs"} {
		n := fixture()
		switch which {
		case "conditions":
			n.Status.Conditions = append(n.Status.Conditions, n.Status.Conditions[0])
		case "taints":
			n.Spec.Taints = append(n.Spec.Taints, n.Spec.Taints[0])
		case "addresses":
			n.Status.Addresses = append(n.Status.Addresses, n.Status.Addresses[0])
		case "podCIDRs":
			n.Spec.PodCIDRs = append(n.Spec.PodCIDRs, n.Spec.PodCIDRs[0])
		}
		if _, e := Project(n, nil); e == nil {
			t.Errorf("accepted duplicate %s", which)
		}
	}
}
func TestEmptyLabelsAndPointers(t *testing.T) {
	a := fixture()
	b := a.DeepCopy()
	a.Labels = nil
	b.Labels = map[string]string{}
	if len(Diff(project(t, a, nil), project(t, b, nil))) != 0 {
		t.Fatal("nil labels differ from empty")
	}
	b.Annotations["example.io/a~b"] = "new"
	d := Diff(project(t, a, nil), project(t, b, nil))
	if len(d) != 1 || d[0].Path != "/metadata/annotations/example.io~1a~0b" {
		t.Fatalf("bad escaping %+v", d)
	}
}
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestDiffMissingNullFalseAndContainers(t *testing.T) {
	if d := Diff(nil, nil); len(d) != 0 {
		t.Fatal("absent roots differ", d)
	}
	a := map[string]any{"removed": false, "null": nil, "container": map[string]any{}, "array": []any{1, 2}}
	b := map[string]any{"added": nil, "null": false, "array": []any{2, 1}, "empty": map[string]any{}}
	d := Diff(a, b)
	want := []string{"/added", "/array", "/container", "/empty", "/null", "/removed"}
	var got []string
	for _, c := range d {
		got = append(got, c.Path)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths %v", got)
	}
	var raw []map[string]any
	if e := json.Unmarshal(mustJSON(t, d), &raw); e != nil {
		t.Fatal(e)
	}
	if _, ok := raw[0]["old"]; ok {
		t.Fatal("missing old serialized")
	}
	if v, ok := raw[0]["new"]; !ok || v != nil {
		t.Fatal("null new lost")
	}
	for i := 0; i < 100; i++ {
		if !reflect.DeepEqual(d, Diff(a, b)) {
			t.Fatal("unstable diff")
		}
	}
}
func TestExactNumbersAvailableToCEL(t *testing.T) {
	n := fixture()
	n.Status.Images = []corev1.ContainerImage{{Names: []string{"a", "b"}, SizeBytes: 9007199254740993}}
	m := project(t, n, []string{"/status/images", "/status/capacity"})
	f, err := filter.Compile("node", []string{"new.status.images[0].sizeBytes == 9007199254740993 && new.status.capacity.cpu == '1'"}, 16384)
	if err != nil {
		t.Fatal(err)
	}
	if ok, errors := f.Eval(map[string]any{"new": m}); !ok || errors != 0 {
		t.Fatal("integer precision/CEL interoperability", ok, errors, m)
	}
	n.Status.Capacity[corev1.ResourceCPU] = resource.MustParse("0.000000001")
	m = project(t, n, []string{"/status/capacity"})
	if m["status"].(map[string]any)["capacity"].(map[string]any)["cpu"] != "0.000000001" {
		t.Fatal("quantity precision lost", m)
	}
}
func BenchmarkProjectDiff(b *testing.B) {
	n := fixture()
	old, _ := Project(n, nil)
	b.ReportAllocs()
	for b.Loop() {
		next, _ := Project(n, nil)
		Diff(old, next)
	}
}
