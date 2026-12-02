package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"kube-state-logger/internal/collector"
	"kube-state-logger/internal/config"
	"kube-state-logger/internal/output"
	"kube-state-logger/internal/telemetry"
)

func run() error {
	path := flag.String("config", "configs/default.yaml", "YAML configuration path")
	check := flag.Bool("check-config", false, "validate configuration and CEL without contacting Kubernetes")
	flag.Parse()
	c, err := config.Load(*path)
	if err != nil {
		return err
	}
	nf, ef, err := collector.Validate(c)
	if err != nil {
		return err
	}
	if *check {
		return nil
	}
	m := telemetry.New()
	out, err := output.New(output.Options{Format: c.Output.Format, MaxRecordBytes: c.Output.MaxRecordBytes, NodeWeight: c.Output.NodeWeight, EventWeight: c.Output.EventWeight, InternalMaxPending: c.Output.InternalMaxPending, InternalRatePerSecond: c.Output.InternalRatePerSecond, NodeQueue: output.QueueOptions{MaxRecords: c.Node.OutputQueue.MaxRecords, MaxBytes: c.Node.OutputQueue.MaxBytes}, EventQueue: output.QueueOptions{MaxRecords: c.Event.OutputQueue.MaxRecords, MaxBytes: c.Event.OutputQueue.MaxBytes}}, os.Stdout, os.Stderr, m)
	if err != nil {
		return err
	}
	klog.SetLoggerWithOptions(logr.New(diagnosticSink{out: out}), klog.ContextualLogger(true))
	var rc *rest.Config
	if c.Kubeconfig == "" {
		rc, err = rest.InClusterConfig()
	} else {
		rc, err = clientcmd.BuildConfigFromFlags("", c.Kubeconfig)
	}
	if err != nil {
		return err
	}
	rc.UserAgent = "kube-state-logger"
	rc.QPS = 50
	rc.Burst = 100
	client, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", c.HTTP.ListenAddress)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	server := &http.Server{Handler: m.Routes(), ReadHeaderTimeout: 5e9}
	go out.Run()
	httpErr := make(chan error, 1)
	go func() {
		if e := server.Serve(listener); e != nil && e != http.ErrServerClosed {
			httpErr <- e
			out.Diagnostic("http_error", e.Error())
			cancel()
		}
	}()
	m.SetReady(true)
	m.SetLive(true)
	err = collector.Run(ctx, client, c, nf, ef, out, m)
	m.SetReady(false)
	_ = server.Close()
	select {
	case e := <-httpErr:
		if err == nil {
			err = e
		}
	default:
	}
	return err
}
func main() {
	if err := run(); err != nil {
		// Configuration may be invalid; JSON is the safe startup diagnostic fallback.
		b, _ := output.Encode("json", output.Record{"kind": "diagnostic", "reason": "startup_error", "message": clip(err.Error())}, 16384)
		fmt.Fprint(os.Stderr, string(b))
		os.Exit(1)
	}
}
