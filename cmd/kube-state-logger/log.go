package main

import (
	"fmt"

	"github.com/go-logr/logr"
	"kube-state-logger/internal/output"
)

// Route client-go diagnostics through the same bounded asynchronous stderr path.
func clip(s string) string {
	if len(s) > 4096 {
		return s[:4096] + " [truncated]"
	}
	return s
}

type diagnosticSink struct{ out *output.Output }

func (s diagnosticSink) Init(logr.RuntimeInfo)             {}
func (s diagnosticSink) Enabled(level int) bool            { return level <= 0 }
func (s diagnosticSink) Info(_ int, msg string, kv ...any) { s.out.Diagnostic("client_go", msg) }
func (s diagnosticSink) Error(err error, msg string, kv ...any) {
	s.out.Diagnostic("client_go", fmt.Sprintf("%s: %s", clip(msg), clip(fmt.Sprint(err))))
}
func (s diagnosticSink) WithValues(...any) logr.LogSink { return s }
func (s diagnosticSink) WithName(string) logr.LogSink   { return s }
