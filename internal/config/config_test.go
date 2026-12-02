package config

import "testing"

func TestStrictConfig(t *testing.T) {
	if _, e := Load("../../configs/default.yaml"); e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"unknown: true", "node: {labels: []}", "node: {workers: 0}", "output: {format: yaml}", "event: {namespaces: [default, default]}", "node: {cels: ['']}", "leaderElection: {retryPeriod: 30s}", "output: {maxRecordBytes: -1}", "{}\n---\n{}"} {
		if _, e := Parse([]byte(s)); e == nil {
			t.Errorf("accepted %s", s)
		}
	}
}
