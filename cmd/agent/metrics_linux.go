//go:build linux

package main

import (
	"bufio"
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
)

type hostMetricsCollector struct {
	mu        sync.Mutex
	prevTotal uint64
	prevIdle  uint64
	hasPrev   bool
}

func newHostMetricsCollector() *hostMetricsCollector {
	c := &hostMetricsCollector{}
	// Seed baseline CPU counters so the first heartbeat reports meaningful delta.
	if total, idle, ok := readProcStatCPU(); ok {
		c.prevTotal = total
		c.prevIdle = idle
		c.hasPrev = true
	}
	return c
}

func (c *hostMetricsCollector) Collect(_ context.Context) client.Metrics {
	return client.Metrics{
		CPUPct:    c.collectCPUPct(),
		MemPct:    readMemPct(),
		DiskPct:   readDiskPct("/"),
		Load1m:    readLoad1m(),
		UptimeSec: readUptimeSec(),
	}
}

func (c *hostMetricsCollector) collectCPUPct() float64 {
	total, idle, ok := readProcStatCPU()
	if !ok {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasPrev {
		c.prevTotal = total
		c.prevIdle = idle
		c.hasPrev = true
		return 0
	}
	dTotal := total - c.prevTotal
	dIdle := idle - c.prevIdle
	c.prevTotal = total
	c.prevIdle = idle
	if dTotal == 0 {
		return 0
	}
	pct := float64(dTotal-dIdle) * 100.0 / float64(dTotal)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func readProcStatCPU() (total uint64, idle uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0, false
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i := 1; i < len(fields); i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			continue
		}
		total += v
		if i == 4 || i == 5 { // idle + iowait
			idle += v
		}
	}
	return total, idle, total > 0
}

func readMemPct() float64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()

	var memTotal, memAvail uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				memTotal, _ = strconv.ParseUint(fields[1], 10, 64)
			}
		} else if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				memAvail, _ = strconv.ParseUint(fields[1], 10, 64)
			}
		}
		if memTotal > 0 && memAvail > 0 {
			break
		}
	}
	if memTotal == 0 {
		return 0
	}
	if memAvail > memTotal {
		return 0
	}
	return float64(memTotal-memAvail) * 100.0 / float64(memTotal)
}

func readDiskPct(path string) float64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil || st.Blocks == 0 {
		return 0
	}
	used := st.Blocks - st.Bfree
	return float64(used) * 100.0 / float64(st.Blocks)
}

func readLoad1m() float64 {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return v
}

func readUptimeSec() int64 {
	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return int64(v)
}

func detectOSInfo() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return "linux"
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			v := strings.TrimPrefix(line, "PRETTY_NAME=")
			v = strings.Trim(v, "\"'")
			if v != "" {
				return v
			}
		}
	}
	return "linux"
}
