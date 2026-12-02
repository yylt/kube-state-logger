// Package node implements detached, canonical Node projections and leaf diffs.
package node

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

var defaultFields = []string{"/spec", "/metadata/labels", "/metadata/annotations", "/status/conditions", "/status/addresses", "/status/capacity", "/status/allocatable", "/status/nodeInfo"}

// ValidateFields accepts whole projection groups or individual spec/status fields.
// Selecting keys inside maps/sets/arrays is intentionally unsupported.
func ValidateFields(fields []string) error {
	allowed := map[string]bool{"/spec": true, "/status": true, "/metadata/labels": true, "/metadata/annotations": true}
	for _, group := range []struct {
		name string
		typ  reflect.Type
	}{{"spec", reflect.TypeOf(corev1.NodeSpec{})}, {"status", reflect.TypeOf(corev1.NodeStatus{})}} {
		for i := 0; i < group.typ.NumField(); i++ {
			key := strings.Split(group.typ.Field(i).Tag.Get("json"), ",")[0]
			if key != "" && key != "-" {
				allowed["/"+group.name+"/"+key] = true
			}
		}
	}
	seen := map[string]bool{}
	for _, f := range fields {
		if !allowed[f] {
			return fmt.Errorf("unsupported node field %q", f)
		}
		if seen[f] {
			return fmt.Errorf("duplicate node field %q", f)
		}
		seen[f] = true
	}
	return nil
}

// Project returns a detached JSON-compatible projection. Empty fields selects defaults.
func Project(n *corev1.Node, fields []string) (map[string]any, error) {
	if n == nil {
		return nil, fmt.Errorf("nil node")
	}
	if err := ValidateFields(fields); err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		fields = defaultFields
	}
	// JSON conversion preserves API omission semantics. Integer JSON numbers are
	// decoded without a float64 round trip and exposed as CEL-compatible int64s.
	raw, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	var all map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err = dec.Decode(&all); err != nil {
		return nil, err
	}
	if err = normalizeNumbers(all); err != nil {
		return nil, err
	}
	full := map[string]any{"metadata": map[string]any{"labels": stringMap(n.Labels), "annotations": stringMap(n.Annotations)}}
	for _, g := range []string{"spec", "status"} {
		if m, ok := all[g].(map[string]any); ok {
			full[g] = m
		} else {
			full[g] = map[string]any{}
		}
	}
	selected := func(path string) bool {
		for _, f := range fields {
			if f == path || strings.HasPrefix(path, f+"/") {
				return true
			}
		}
		return false
	}
	status := full["status"].(map[string]any)
	spec := full["spec"].(map[string]any)
	if selected("/status/conditions") {
		m := map[string]any{}
		for _, c := range n.Status.Conditions {
			k := string(c.Type)
			if _, ok := m[k]; ok {
				return nil, fmt.Errorf("duplicate condition type %q", k)
			}
			m[k] = map[string]any{"status": string(c.Status), "reason": c.Reason, "message": c.Message, "lastTransitionTime": c.LastTransitionTime.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")}
		}
		status["conditions"] = m
	}
	if selected("/status/addresses") {
		m := map[string]any{}
		for _, a := range n.Status.Addresses {
			k := string(a.Type)
			child, ok := m[k].(map[string]any)
			if !ok {
				child = map[string]any{}
				m[k] = child
			}
			if _, exists := child[a.Address]; exists {
				return nil, fmt.Errorf("duplicate address %q/%q", k, a.Address)
			}
			child[a.Address] = true
		}
		status["addresses"] = m
	}
	for _, r := range []struct {
		name   string
		values corev1.ResourceList
	}{{"capacity", n.Status.Capacity}, {"allocatable", n.Status.Allocatable}} {
		if selected("/status/" + r.name) {
			m := map[string]any{}
			for k, q := range r.values {
				v := q.AsDec().String()
				if strings.Contains(v, ".") {
					v = strings.TrimRight(strings.TrimRight(v, "0"), ".")
				}
				m[string(k)] = v
			}
			status[r.name] = m
		}
	}
	if selected("/spec/taints") {
		m := map[string]any{}
		for _, t := range n.Spec.Taints {
			child, ok := m[t.Key].(map[string]any)
			if !ok {
				child = map[string]any{}
				m[t.Key] = child
			}
			effect := string(t.Effect)
			if _, exists := child[effect]; exists {
				return nil, fmt.Errorf("duplicate taint %q/%q", t.Key, effect)
			}
			v := map[string]any{"value": t.Value}
			if t.TimeAdded != nil {
				v["timeAdded"] = t.TimeAdded.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
			}
			child[effect] = v
		}
		spec["taints"] = m
	}
	if selected("/spec/podCIDRs") {
		m := map[string]any{}
		for _, s := range n.Spec.PodCIDRs {
			if _, exists := m[s]; exists {
				return nil, fmt.Errorf("duplicate podCIDR %q", s)
			}
			m[s] = true
		}
		spec["podCIDRs"] = m
	}
	result := map[string]any{}
	for _, f := range fields {
		parts := strings.Split(strings.TrimPrefix(f, "/"), "/")
		src := full
		dst := result
		for i, p := range parts {
			v, ok := src[p]
			if !ok {
				break
			}
			if i == len(parts)-1 {
				dst[p] = v
				break
			}
			next, ok := dst[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				dst[p] = next
			}
			dst = next
			src = v.(map[string]any)
		}
	}
	return result, nil
}
func normalizeNumbers(value any) error {
	var visit func(any) (any, error)
	visit = func(v any) (any, error) {
		switch x := v.(type) {
		case json.Number:
			n, err := x.Int64()
			if err != nil {
				return nil, fmt.Errorf("non-integral or overflowing Node number %q: %w", x, err)
			}
			return n, nil
		case map[string]any:
			for k, item := range x {
				next, err := visit(item)
				if err != nil {
					return nil, err
				}
				x[k] = next
			}
		case []any:
			for i, item := range x {
				next, err := visit(item)
				if err != nil {
					return nil, err
				}
				x[i] = next
			}
		}
		return v, nil
	}
	_, err := visit(value)
	return err
}
func stringMap(in map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Change distinguishes missing values from existing JSON nulls.
type Change struct {
	Path      string `json:"path"`
	OldExists bool   `json:"oldExists"`
	NewExists bool   `json:"newExists"`
	Old       any    `json:"-"`
	New       any    `json:"-"`
}

func (c Change) MarshalJSON() ([]byte, error) {
	m := map[string]any{"path": c.Path, "oldExists": c.OldExists, "newExists": c.NewExists}
	if c.OldExists {
		m["old"] = c.Old
	}
	if c.NewExists {
		m["new"] = c.New
	}
	return json.Marshal(m)
}
func escape(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1") }

// Diff emits sorted leaf changes. Arrays other than canonical sets remain ordered values.
func Diff(old, new map[string]any) []Change {
	changes := []Change{}
	var walk func(string, any, bool, any, bool)
	walk = func(path string, a any, ae bool, b any, be bool) {
		if (!ae && !be) || (ae && be && reflect.DeepEqual(a, b)) {
			return
		}
		am, aok := a.(map[string]any)
		bm, bok := b.(map[string]any)
		if (aok || !ae) && (bok || !be) && (len(am) > 0 || len(bm) > 0) {
			keys := map[string]bool{}
			for k := range am {
				keys[k] = true
			}
			for k := range bm {
				keys[k] = true
			}
			for k := range keys {
				av, ax := am[k]
				bv, bx := bm[k]
				walk(path+"/"+escape(k), av, ax, bv, bx)
			}
			return
		}
		changes = append(changes, Change{path, ae, be, a, b})
	}
	walk("", old, old != nil, new, new != nil)
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes
}
