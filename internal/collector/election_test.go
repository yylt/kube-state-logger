package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"kube-state-logger/internal/config"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

// These fixtures use the real typed HTTP client and client-go elector, not fake
// client reactors. They exercise Lease transport and process lifecycle, but not
// API-server admission/CAS, distributed clock skew or real cluster failover.
type electionFixture struct {
	mu        sync.Mutex
	lease     *coordinationv1.Lease
	failRenew atomic.Bool
	leases    atomic.Int64
	business  atomic.Int64
	started   chan struct{}
	stopped   chan struct{}
	leaseSeen chan struct{}
	once      sync.Once
}

func (f *electionFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(r.URL.Path, "/leases") {
		f.leases.Add(1)
		f.once.Do(func() { close(f.leaseSeen) })
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodGet {
			if f.lease == nil {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`)
				return
			}
			_ = json.NewEncoder(w).Encode(f.lease)
			return
		}
		if f.failRenew.Load() {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
			return
		}
		var lease coordinationv1.Lease
		if err := json.NewDecoder(r.Body).Decode(&lease); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		lease.APIVersion = "coordination.k8s.io/v1"
		lease.Kind = "Lease"
		lease.ResourceVersion = "fixture-rv"
		f.lease = &lease
		_ = json.NewEncoder(w).Encode(&lease)
		return
	}
	f.business.Add(1)
	if r.URL.Query().Get("watch") == "true" {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		f.started <- struct{}{}
		<-r.Context().Done()
		f.stopped <- struct{}{}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/nodes") {
		fmt.Fprint(w, `{"apiVersion":"v1","kind":"NodeList","metadata":{"resourceVersion":"nodes-rv"},"items":[{"metadata":{"name":"n","uid":"u","resourceVersion":"node-rv"}}]}`)
	} else {
		fmt.Fprint(w, `{"apiVersion":"events.k8s.io/v1","kind":"EventList","metadata":{"resourceVersion":"events-rv"},"items":[]}`)
	}
}
func newElectionFixture(t *testing.T) (*electionFixture, kubernetes.Interface) {
	t.Helper()
	f := &electionFixture{started: make(chan struct{}, 10), stopped: make(chan struct{}, 10), leaseSeen: make(chan struct{})}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, QPS: 100, Burst: 100, ContentConfig: rest.ContentConfig{ContentType: "application/json", AcceptContentTypes: "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	return f, client
}
func electionConfig() config.Config {
	c := config.Defaults()
	c.Node.Workers = 1
	c.Event.Workers = 1
	c.Node.EmitInitialSnapshots = true
	c.LeaderElection.LeaseDuration = 2 * time.Second
	c.LeaderElection.RenewDeadline = 500 * time.Millisecond
	c.LeaderElection.RetryPeriod = 80 * time.Millisecond
	return c
}
func electionOutput(t *testing.T, w io.Writer) (*output.Output, *telemetry.Metrics) {
	t.Helper()
	m := telemetry.New()
	o, err := output.New(output.Options{InternalRatePerSecond: 1000}, w, io.Discard, m)
	if err != nil {
		t.Fatal(err)
	}
	return o, m
}
func waitElectionSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for " + what)
	}
}
func waitElectionRun(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run failed to stop and drain")
	}
}
func startElectionRun(t *testing.T, ctx context.Context, client kubernetes.Interface, c config.Config, o *output.Output, m *telemetry.Metrics) <-chan error {
	t.Helper()
	nf, ef, err := Validate(c)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- Run(ctx, client, c, nf, ef, o, m) }()
	return done
}

func TestElectionStandbyNeverListsOrWatches(t *testing.T) {
	f, client := newElectionFixture(t)
	now := metav1.NowMicro()
	holder := "another-instance"
	duration := int32(60)
	f.lease = &coordinationv1.Lease{TypeMeta: metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"}, ObjectMeta: metav1.ObjectMeta{Name: "held", ResourceVersion: "held-rv"}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &duration, AcquireTime: &now, RenewTime: &now}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o, m := electionOutput(t, io.Discard)
	done := startElectionRun(t, ctx, client, electionConfig(), o, m)
	waitElectionSignal(t, f.leaseSeen, "standby Lease lookup")
	cancel()
	waitElectionRun(t, done)
	if n := f.business.Load(); n != 0 {
		t.Fatalf("standby made %d business API requests", n)
	}
	if f.leases.Load() == 0 {
		t.Fatal("standby bypassed election")
	}
}
func TestElectionDisabledNeverAccessesLease(t *testing.T) {
	f, client := newElectionFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var b bytes.Buffer
	o, m := electionOutput(t, &b)
	c := electionConfig()
	c.LeaderElection.Enabled = false
	done := startElectionRun(t, ctx, client, c, o, m)
	waitElectionSignal(t, f.started, "Node/Event watch")
	waitElectionSignal(t, f.started, "second watch")
	cancel()
	waitElectionRun(t, done)
	if f.leases.Load() != 0 {
		t.Fatal("disabled election accessed Lease API")
	}
	if f.business.Load() < 4 {
		t.Fatal("disabled collection did not list and watch both flows")
	}
	if !strings.Contains(b.String(), `"kind":"node.snapshot"`) {
		t.Fatal("accepted snapshot not drained", b.String())
	}
}

type electionGateWriter struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	buf     bytes.Buffer
}

func (w *electionGateWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return w.buf.Write(p)
}
func TestElectionLossStopsIntakeAndDrainsBeforeReturn(t *testing.T) {
	f, client := newElectionFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &electionGateWriter{entered: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(w.release) })
	o, m := electionOutput(t, w)
	done := startElectionRun(t, ctx, client, electionConfig(), o, m)
	waitElectionSignal(t, f.started, "leader first watch")
	waitElectionSignal(t, f.started, "leader second watch")
	f.failRenew.Store(true)
	waitElectionSignal(t, f.stopped, "watch cancellation after Lease loss")
	waitElectionSignal(t, f.stopped, "second watch cancellation after Lease loss")
	waitElectionSignal(t, w.entered, "drain writer")
	// The parent context remains live: loss, not SIGTERM, must stop intake. Output
	// may remain blocked indefinitely until its external sink becomes writable.
	if ctx.Err() != nil {
		t.Fatal("parent context unexpectedly cancelled")
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned before blocked output drained: %v", err)
	default:
	}
	requests := f.business.Load()
	release.Do(func() { close(w.release) })
	waitElectionRun(t, done)
	if f.business.Load() != requests {
		t.Fatal("business intake restarted after leadership loss")
	}
	if !strings.Contains(w.buf.String(), `"kind":"node.snapshot"`) {
		t.Fatal("accepted work lost during drain", w.buf.String())
	}
}
