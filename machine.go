package main

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// How many workers a new manager gets on this machine.

const maxWorkers = 16

var memTotalRe = regexp.MustCompile(`(?m)^MemTotal:\s+([0-9]+) kB$`)

// machine returns 0 for memory that it can't read.
func machine() (gb float64, cpus int) {
	b, _ := os.ReadFile("/proc/meminfo")
	if f := memTotalRe.FindSubmatch(b); f != nil {
		kb, _ := strconv.ParseFloat(string(f[1]), 64)
		gb = kb / (1 << 20)
	}
	return gb, runtime.NumCPU()
}

func gigabytes(memory string) float64 {
	n, _ := strconv.ParseFloat(strings.TrimRight(memory, "mg"), 64)
	if strings.HasSuffix(memory, "m") {
		n /= 1024
	}
	return n
}

// promised is what the other managers may use.
func promised() (gb float64) {
	for _, m := range managers() {
		if c, err := m.config(); err == nil {
			gb += gigabytes(c.Memory)
		}
	}
	return
}

// memoryFor counts 1 GB for the manager and 2 GB for each worker.
func memoryFor(workers int) string { return fmt.Sprintf("%dg", 1+2*workers) }

// suggestWorkers leaves half of the memory and half of the CPUs to the rest of
// the machine. More than 4 would mostly use up your Claude plan faster.
func suggestWorkers(gb, promised float64, cpus int) int {
	return max(1, min(int((gb/2-promised-1)/2), cpus/2, 4))
}
