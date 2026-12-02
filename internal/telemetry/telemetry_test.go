package telemetry

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthAndPrivateMetrics(t *testing.T) {
	m := New()
	other := New()
	m.Count("received_total", "node", "")
	m.Set("queue_bytes", "node", "output", 10)
	for _, test := range []struct {
		path   string
		status int
	}{{"/livez", 200}, {"/readyz", 503}, {"/metrics", 200}} {
		w := httptest.NewRecorder()
		m.Routes().ServeHTTP(w, httptest.NewRequest("GET", test.path, nil))
		if w.Code != test.status {
			t.Fatalf("%s: %d", test.path, w.Code)
		}
	}
	m.SetReady(true)
	m.Set("stream_available", "event", "", 0)
	w := httptest.NewRecorder()
	m.ReadyHandler().ServeHTTP(w, httptest.NewRequest("GET", "/readyz", nil))
	if w.Code != 200 {
		t.Fatal("standby/unavailable stream must still ready")
	}
	w = httptest.NewRecorder()
	other.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if strings.Contains(w.Body.String(), `flow="node"`) {
		t.Fatal("global registry leaked")
	}
}
func TestLabelsBounded(t *testing.T) {
	m := New()
	for i := 0; i < 100; i++ {
		s := strings.Repeat("x", i+1)
		m.Count("output_dropped_total", s, s)
		m.Set("queue_bytes", s, s, 1)
		m.Count(s, s, s)
	}
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	text := w.Body.String()
	if !strings.Contains(text, `kube_state_logger_output_dropped_total{flow="other",reason="other"} 100`) {
		t.Fatal(text)
	}
	if strings.Contains(text, `flow="xxxx`) {
		t.Fatal("high cardinality label")
	}
}
