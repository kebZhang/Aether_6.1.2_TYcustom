// SPDX-License-Identifier: Apache-2.0
//
// [logON 1203] TYcustom bessd RPC log: ring buffer and writer thread. See
// ty_rpclog.h.

#include "ty_rpclog.h"

#include <algorithm>
#include <atomic>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <memory>
#include <mutex>
#include <thread>

namespace bess {
namespace tylog {
namespace {

constexpr uint64_t kRingSize = 1 << 14;  // power of two, ~2.5 MiB of records
constexpr const char* kDefaultPath = "/tmp/BESSD_rpc_log.txt";
constexpr const char* kEnvPath = "BESSD_RPC_LOG_PATH";

std::unique_ptr<TyRpcRec[]> g_ring;
std::atomic<uint64_t> g_head{0};  // next slot the producer writes
std::atomic<uint64_t> g_tail{0};  // next slot the writer reads
std::atomic<uint64_t> g_dropped{0};
std::once_flag g_once;

// RFC3339 UTC with 9 fractional digits (same instant format as the Go logs);
// "" for 0.
int FormatTime(char* out, size_t cap, int64_t ns) {
  if (ns == 0) {
    out[0] = '\0';
    return 0;
  }
  time_t sec = static_cast<time_t>(ns / 1000000000LL);
  long frac = static_cast<long>(ns % 1000000000LL);
  struct tm tm_utc;
  gmtime_r(&sec, &tm_utc);
  char date[40];
  size_t d = strftime(date, sizeof(date), "%Y-%m-%dT%H:%M:%S", &tm_utc);
  date[d] = '\0';
  return snprintf(out, cap, "%s.%09ldZ", date, frac);
}

int FormatRec(char* line, size_t cap, const TyRpcRec& r) {
  char t_enter[64], t_locked[64], t_done[64];
  if (FormatTime(t_enter, sizeof(t_enter), r.h_enter) < 0 ||
      FormatTime(t_locked, sizeof(t_locked), r.h_locked) < 0 ||
      FormatTime(t_done, sizeof(t_done), r.h_done) < 0) {
    return -1;
  }
  return snprintf(line, cap,
                  "{\"nf\":\"BESSD\",\"rpc_id\":%llu,\"method\":\"%s\","
                  "\"name\":\"%s\",\"cmd\":\"%s\",\"peer\":\"%s\","
                  "\"h_enter\":\"%s\",\"h_locked\":\"%s\",\"h_done\":\"%s\","
                  "\"errcode\":%d,\"tid\":%u}\n",
                  static_cast<unsigned long long>(r.rpc_id), r.method, r.name,
                  r.cmd, r.peer, t_enter, t_locked, t_done, r.errcode, r.tid);
}

void WriterLoop() {
  const char* env = std::getenv(kEnvPath);
  const char* path = (env != nullptr && env[0] != '\0') ? env : kDefaultPath;
  // Never take bessd down: if the file cannot be opened, keep draining.
  FILE* f = std::fopen(path, "a");
  if (f != nullptr) {
    setvbuf(f, nullptr, _IOFBF, 1 << 20);
  }
  uint64_t last_dropped = 0;
  char line[512];
  for (;;) {
    std::this_thread::sleep_for(std::chrono::milliseconds(200));
    uint64_t tail = g_tail.load(std::memory_order_relaxed);
    const uint64_t head = g_head.load(std::memory_order_acquire);
    for (; tail != head; tail++) {
      if (f != nullptr) {
        int n = FormatRec(line, sizeof(line), g_ring[tail & (kRingSize - 1)]);
        if (n > 0) {
          size_t len = std::min(static_cast<size_t>(n), sizeof(line) - 1);
          if (std::fwrite(line, 1, len, f) != len) {
            // disk full or similar: keep going, the next lines may fit
          }
        }
      }
      g_tail.store(tail + 1, std::memory_order_release);
    }
    if (f != nullptr) {
      uint64_t d = g_dropped.load(std::memory_order_relaxed);
      if (d != last_dropped) {
        last_dropped = d;
        std::fprintf(f, "{\"nf\":\"BESSD\",\"event\":\"dropped\",\"total\":%llu}\n",
                     static_cast<unsigned long long>(d));
      }
      std::fflush(f);
    }
  }
}

void Start() {
  g_ring.reset(new TyRpcRec[kRingSize]);
  try {
    // Created by a gRPC handler thread: it inherits that non-worker thread's
    // CPU affinity, not a datapath worker's core.
    std::thread(WriterLoop).detach();
  } catch (...) {
    // No writer: the ring fills up and every later record is dropped.
  }
}

}  // namespace

void Push(const TyRpcRec& r) {
  std::call_once(g_once, Start);
  const uint64_t head = g_head.load(std::memory_order_relaxed);
  const uint64_t tail = g_tail.load(std::memory_order_acquire);
  if (head - tail >= kRingSize) {
    g_dropped.fetch_add(1, std::memory_order_relaxed);
    return;
  }
  std::memcpy(&g_ring[head & (kRingSize - 1)], &r, sizeof(r));
  g_head.store(head + 1, std::memory_order_release);
}

}  // namespace tylog
}  // namespace bess
