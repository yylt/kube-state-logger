// Package config loads the restart-only, strict YAML configuration.
package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

type Queue struct {
	MaxRecords int   `yaml:"maxRecords"`
	MaxBytes   int64 `yaml:"maxBytes"`
}
type Config struct {
	Kubeconfig string `yaml:"kubeconfig"`
	HTTP       struct {
		ListenAddress string `yaml:"listenAddress"`
	} `yaml:"http"`
	LeaderElection struct {
		Enabled       bool          `yaml:"enabled"`
		Namespace     string        `yaml:"namespace"`
		Name          string        `yaml:"name"`
		LeaseDuration time.Duration `yaml:"leaseDuration"`
		RenewDeadline time.Duration `yaml:"renewDeadline"`
		RetryPeriod   time.Duration `yaml:"retryPeriod"`
	} `yaml:"leaderElection"`
	Node struct {
		EmitInitialSnapshots bool     `yaml:"emitInitialSnapshots"`
		Workers              int      `yaml:"workers"`
		Fields               []string `yaml:"fields"`
		CELs                 []string `yaml:"cels"`
		InputQueue           Queue    `yaml:"inputQueue"`
		OutputQueue          Queue    `yaml:"outputQueue"`
		BaselineMaxBytes     int64    `yaml:"baselineMaxBytes"`
	} `yaml:"node"`
	Event struct {
		EmitInitialEvents bool     `yaml:"emitInitialEvents"`
		Workers           int      `yaml:"workers"`
		Namespaces        []string `yaml:"namespaces"`
		FieldSelector     string   `yaml:"fieldSelector"`
		CELs              []string `yaml:"cels"`
		InputQueue        Queue    `yaml:"inputQueue"`
		OutputQueue       Queue    `yaml:"outputQueue"`
		Cache             struct {
			MaxEntries int   `yaml:"maxEntries"`
			MaxBytes   int64 `yaml:"maxBytes"`
		} `yaml:"cache"`
	} `yaml:"event"`
	CEL struct {
		MaxExpressionBytes int `yaml:"maxExpressionBytes"`
	} `yaml:"cel"`
	Output struct {
		Format                string `yaml:"format"`
		MaxRecordBytes        int    `yaml:"maxRecordBytes"`
		NodeWeight            int    `yaml:"nodeWeight"`
		EventWeight           int    `yaml:"eventWeight"`
		InternalMaxPending    int    `yaml:"internalMaxPending"`
		InternalRatePerSecond int    `yaml:"internalRatePerSecond"`
	} `yaml:"output"`
}

func Defaults() Config {
	var c Config
	c.HTTP.ListenAddress = ":8080"
	c.LeaderElection.Enabled = true
	c.LeaderElection.Namespace = "kube-system"
	c.LeaderElection.Name = "kube-state-logger"
	c.LeaderElection.LeaseDuration = 30 * time.Second
	c.LeaderElection.RenewDeadline = 20 * time.Second
	c.LeaderElection.RetryPeriod = 5 * time.Second
	c.Node.Workers = 4
	c.Node.Fields = []string{"/spec", "/metadata/labels", "/metadata/annotations", "/status/conditions", "/status/addresses", "/status/capacity", "/status/allocatable", "/status/nodeInfo"}
	c.Node.InputQueue = Queue{2048, 67108864}
	c.Node.OutputQueue = Queue{4096, 33554432}
	c.Node.BaselineMaxBytes = 1073741824
	c.Event.Workers = 4
	c.Event.InputQueue = Queue{8192, 67108864}
	c.Event.OutputQueue = Queue{8192, 33554432}
	c.Event.Cache.MaxEntries = 100000
	c.Event.Cache.MaxBytes = 67108864
	c.CEL.MaxExpressionBytes = 16384
	c.Output.Format = "json"
	c.Output.MaxRecordBytes = 262144
	c.Output.NodeWeight = 4
	c.Output.EventWeight = 1
	c.Output.InternalMaxPending = 128
	c.Output.InternalRatePerSecond = 10
	return c
}
func Load(path string) (Config, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return Config{}, e
	}
	return Parse(b)
}
func Parse(b []byte) (Config, error) {
	c := Defaults()
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if e := d.Decode(&c); e != nil {
		return c, e
	}
	var extra any
	if e := d.Decode(&extra); e != io.EOF {
		return c, fmt.Errorf("expected one YAML document")
	}
	return c, c.Validate()
}
func (c Config) Validate() error {
	if c.HTTP.ListenAddress == "" {
		return fmt.Errorf("http.listenAddress is required")
	}
	l := c.LeaderElection
	if len(validation.IsDNS1123Subdomain(l.Name)) > 0 || len(validation.IsDNS1123Label(l.Namespace)) > 0 {
		return fmt.Errorf("invalid Lease name/namespace")
	}
	if l.RetryPeriod <= 0 || l.RenewDeadline <= time.Duration(float64(l.RetryPeriod)*1.2) || l.LeaseDuration <= l.RenewDeadline {
		return fmt.Errorf("Lease durations require leaseDuration > renewDeadline > 1.2 * retryPeriod > 0")
	}
	for _, q := range []Queue{c.Node.InputQueue, c.Node.OutputQueue, c.Event.InputQueue, c.Event.OutputQueue} {
		if q.MaxRecords <= 0 || q.MaxBytes <= 0 {
			return fmt.Errorf("queue capacities must be positive")
		}
	}
	if c.Node.Workers <= 0 || c.Event.Workers <= 0 || c.Node.Workers > 256 || c.Event.Workers > 256 {
		return fmt.Errorf("workers must be 1..256")
	}
	if c.Node.BaselineMaxBytes <= 0 || c.Event.Cache.MaxEntries < c.Event.Workers || c.Event.Cache.MaxBytes < int64(c.Event.Workers) {
		return fmt.Errorf("invalid baseline/cache capacity")
	}
	if c.Output.Format != "json" && c.Output.Format != "txt" {
		return fmt.Errorf("output.format must be json or txt")
	}
	if c.Output.MaxRecordBytes <= 0 || c.Output.NodeWeight <= 0 || c.Output.EventWeight <= 0 || c.Output.InternalMaxPending <= 0 || c.Output.InternalRatePerSecond <= 0 || c.CEL.MaxExpressionBytes <= 0 {
		return fmt.Errorf("output/CEL capacities must be positive")
	}
	seen := map[string]bool{}
	for _, ns := range c.Event.Namespaces {
		if len(validation.IsDNS1123Label(ns)) > 0 || seen[ns] {
			return fmt.Errorf("invalid or duplicate namespace %q", ns)
		}
		seen[ns] = true
	}
	for _, list := range [][]string{c.Node.CELs, c.Event.CELs} {
		for _, s := range list {
			if strings.TrimSpace(s) == "" || len(s) > c.CEL.MaxExpressionBytes {
				return fmt.Errorf("invalid CEL expression length")
			}
		}
	}
	return nil
}
