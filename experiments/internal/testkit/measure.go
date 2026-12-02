/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package testkit

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// EnvFull is the environment variable that turns on the full-scale
// measurements; without it they are skipped and only the fast correctness
// tests run.
const EnvFull = "SDA_EXPERIMENTS"

// RequireFull skips a test unless SDA_EXPERIMENTS=1.
func RequireFull(t *testing.T) {
	t.Helper()
	if os.Getenv(EnvFull) != "1" {
		t.Skipf("set %s=1 to run the full-scale measurement", EnvFull)
	}
}

// Measure runs op at least three times and for at least 200ms, unless the
// first run already takes two seconds, and returns the time and bytes
// allocated per run.
func Measure(op func()) (time.Duration, int64) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	n, start := 0, time.Now()
	for {
		op()
		n++
		if elapsed := time.Since(start); elapsed > 2*time.Second || n >= 3 && elapsed > 200*time.Millisecond {
			break
		}
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	return elapsed / time.Duration(n), int64(after.TotalAlloc-before.TotalAlloc) / int64(n)
}

// Heap returns how much the live heap grows per copy of what build returns.
func Heap(copies int, build func() any) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	kept := make([]any, copies)
	for i := range kept {
		kept[i] = build()
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(kept)
	return (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / int64(copies)
}

// Duration formats a duration with three significant figures or so.
func Duration(d time.Duration) string {
	switch {
	case d >= 10*time.Second:
		return d.Round(100 * time.Millisecond).String()
	case d >= 10*time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	default:
		return d.Round(time.Microsecond).String()
	}
}

// Bytes formats a byte count in KiB, MiB or GiB.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
}

// Table collects rows and logs them as one markdown table.
type Table struct {
	Header []string
	rows   [][]string
}

// Add appends a row; cells are formatted with %v.
func (t *Table) Add(cells ...any) {
	row := make([]string, len(cells))
	for i, c := range cells {
		row[i] = fmt.Sprint(c)
	}
	t.rows = append(t.rows, row)
}

// Log writes the table to the test log under a title.
func (t *Table) Log(tb testing.TB, title string) {
	tb.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n\n| %s |\n|%s\n", title, strings.Join(t.Header, " | "), strings.Repeat("---|", len(t.Header)))
	for _, row := range t.rows {
		fmt.Fprintf(&b, "| %s |\n", strings.Join(row, " | "))
	}
	tb.Log(b.String())
}
