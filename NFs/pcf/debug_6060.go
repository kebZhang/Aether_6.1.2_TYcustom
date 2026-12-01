// SPDX-License-Identifier: Apache-2.0
//
// TYcustom :6060 debug port (12-01, was gc_trigger.go; plan:
// Modify_PLAN/Go_profile_plan_1130.md). The same file is in all 9 NFs
// (8 control-plane NFs + the UPF's pfcp-agent). One listener, one mux:
//   /gc                one full GC on demand (unchanged from gc_trigger.go)
//   /debug/pprof/*     Go pprof: profile, trace, heap, allocs, goroutine, mutex,
//                      block, ...; heap?gc=1 runs one full GC first (the
//                      Free5gc-TYcustom way of forcing a GC)
//   /debug/schedstat   scheduler-latency fold, same JSON as Free5gc-TYcustom
//
// This file changes no GC setting. Whether this NF collects on its own is
// decided only by the pod environment (GOGC, GOMEMLIMIT). MemProfileRate stays
// at the Go default too.
//
// /gc: runtime.GC returns only after mark and sweep are finished, so the reply
// comes after the whole GC. Reply = plain "key value" lines:
//   gogc         GOGC in effect in this process: "off" or the percent
//   auto_gc      GCs since the process started that were not forced
//                (NumGC - NumForcedGC); stays 0 while GC is off
//   heap_before  HeapAlloc before this GC: what the last run left on the heap
//   heap_after   HeapAlloc after this GC
//
// Without requests the listener only waits. The only cost paid all the time is
// the mutex/block sampling, see profileSampling.
//
// Side effect: importing net/http/pprof also registers /debug/pprof/* on
// http.DefaultServeMux, so any server in this process that uses the default mux
// (the metrics port) serves them too. Nothing runs unless they are requested.

package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"runtime/metrics"
	"sync"
	"time"
)

// profileSampling: true = the mutex and block profiles collect samples, at the
// same rates as Free5gc-TYcustom; false = they stay empty and the runtime
// samples exactly as it did before this file existed. Every endpoint is served
// either way. Two images compared with each other must use the same value.
const profileSampling = true

func init() {
	// In init, so sampling starts before main and covers the NF's whole life.
	if profileSampling {
		runtime.SetMutexProfileFraction(5) // sample ~1/5 of mutex contention events
		runtime.SetBlockProfileRate(10000) // sample a blocking event ~every 10us blocked
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/gc", forceGC)
	mux.HandleFunc("/debug/pprof/", pprof.Index) // also heap, allocs, goroutine, mutex, block, threadcreate
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("/debug/schedstat", serveSchedStat)
	go func() {
		if err := http.ListenAndServe(":6060", mux); err != nil {
			fmt.Fprintln(os.Stderr, "TYcustom :6060:", err)
		}
	}()
}

func forceGC(w http.ResponseWriter, _ *http.Request) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	runtime.GC()
	runtime.ReadMemStats(&after)

	s := []metrics.Sample{{Name: "/gc/gogc:percent"}} // GOGC=off reads as -1
	metrics.Read(s)
	gogc := "off"
	if p := int64(s[0].Value.Uint64()); p >= 0 {
		gogc = fmt.Sprint(p)
	}

	fmt.Fprintf(w, "gogc %s\nauto_gc %d\nheap_before %d\nheap_after %d\n",
		gogc, after.NumGC-after.NumForcedGC, before.HeapAlloc, after.HeapAlloc)
}

// --- /debug/schedstat: copied from Free5gc-TYcustom
// NFs/amf/internal/accesslog/schedstat.go. Only the names are unexported and
// the handler is on the mux above instead of the default mux; the JSON is the
// same. ---

// schedTrackingPeriod mirrors the Go runtime's gTrackingPeriod
// (runtime/runtime2.go, 8 in go1.27.1). The runtime only records a
// runnable-duration sample for every 8th transition out of _Grunning per
// goroutine, so the histogram's count is roughly 1/8 of the real number of
// scheduling events and both the count and the total time must be multiplied by
// this to recover actual values.
const schedTrackingPeriod = 8

var (
	schedMu      sync.Mutex
	schedSamples = []metrics.Sample{
		{Name: "/sched/latencies:seconds"},
		{Name: "/sched/goroutines:goroutines"},
	}
)

// schedSnap is a cumulative reading taken at one instant. Every field counts
// from process start and only ever grows, so a single snapshot is meaningless on
// its own -- take one before and one after a run and use the difference.
type schedSnap struct {
	Wall       string  `json:"wall"`
	Count      uint64  `json:"count"`      // sampled runnable->running transitions
	TotalSec   float64 `json:"total_sec"`  // sampled goroutine-seconds (NOT yet x8)
	Goroutines uint64  `json:"goroutines"` // goroutines alive right now
}

// schedSnapshot reads runtime/metrics once and folds the scheduling-latency
// histogram down to a scalar count and total. It runs only when the endpoint is
// scraped, never on a request path.
//
// schedSamples is a package-level slice reused across calls (metrics.Read fills
// it in place), so the mutex is what makes concurrent scrapes safe.
func schedSnapshot() schedSnap {
	schedMu.Lock()
	defer schedMu.Unlock()

	metrics.Read(schedSamples)
	h := schedSamples[0].Value.Float64Histogram()

	s := schedSnap{Wall: time.Now().UTC().Format(time.RFC3339Nano)}
	for i, c := range h.Counts {
		if c == 0 {
			continue
		}
		// Approximate each bucket by its midpoint. The open-ended first and last
		// buckets have no finite midpoint, so collapse them onto their one
		// finite edge rather than producing an infinite total.
		lo, hi := h.Buckets[i], h.Buckets[i+1]
		if math.IsInf(lo, -1) {
			lo = hi
		}
		if math.IsInf(hi, +1) {
			hi = lo
		}
		s.Count += c
		s.TotalSec += float64(c) * (lo + hi) / 2
	}
	s.Goroutines = schedSamples[1].Value.Uint64()
	return s
}

func serveSchedStat(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(schedSnapshot())
}
