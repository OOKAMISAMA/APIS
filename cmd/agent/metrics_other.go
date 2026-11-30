//go:build !linux

package main

import (
	"context"
	"runtime"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
)

type hostMetricsCollector struct{}

func newHostMetricsCollector() *hostMetricsCollector {
	return &hostMetricsCollector{}
}

func (c *hostMetricsCollector) Collect(_ context.Context) client.Metrics {
	return client.Metrics{}
}

func detectOSInfo() string {
	return runtime.GOOS
}
