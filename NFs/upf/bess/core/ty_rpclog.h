// SPDX-License-Identifier: Apache-2.0
//
// [logON 1203] TYcustom bessd RPC log (Aether_6.1.2_TYcustom
// Modify_PLAN/Debug_UPF_plan_1203.md): one JSON line per ModuleCommand to
// /tmp/BESSD_rpc_log.txt (override: BESSD_RPC_LOG_PATH):
//   h_enter   handler entered, before bessctl's global mutex_
//   h_locked  mutex_ acquired
//   h_done    handler finished (still holding mutex_)
//   rpc_id    the id pfcpiface sent as gRPC metadata x-ty-rpc-id; it is the
//             rpc_id of the matching UPF_grpc_log line. 0 = another client
//             (routectl, bessctl web ...), told apart by peer.
// plus method, module name, command, peer, error code and thread id.
//
// Hot path: clock_gettime and copying a fixed-size record into a ring buffer;
// no glog, no snprintf, no file I/O. Push runs while the handler still holds
// mutex_, which makes it the only producer. One writer thread, started by the
// first record, formats and writes the lines every 200 ms. A full ring drops
// the record and counts it. With kTyLogEnabled false every call site is a
// constant-false branch: no ring, no thread, no clock read.

#ifndef BESS_TY_RPCLOG_H_
#define BESS_TY_RPCLOG_H_

#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>

#include <cstddef>
#include <cstdint>
#include <string>

namespace bess {
namespace tylog {

// TYcustom log switch of bessd [logON 1203]. It must equal
// NFs/upf/internal/accesslog/switch.go; Update_Aether/build_aether_images.sh
// refuses to build otherwise. Keep the line below exactly in the form
// "constexpr bool kTyLogEnabled = true;" or "... = false;".
constexpr bool kTyLogEnabled = true;

// One line. Fixed size, no pointers: copying it never allocates.
struct TyRpcRec {
  uint64_t rpc_id;
  int64_t h_enter;   // CLOCK_REALTIME ns, 0 = not reached
  int64_t h_locked;
  int64_t h_done;
  int32_t errcode;   // response->error().code()
  uint32_t tid;
  char method[16];
  char name[32];     // module name, truncated
  char cmd[16];      // command, truncated
  char peer[48];     // ServerContext::peer(), truncated
};

// CLOCK_REALTIME in ns: the same clock as Go's time.Now().UnixNano() in
// pfcpiface (same pod, same host), so the two logs can be subtracted.
inline int64_t NowNs() {
  struct timespec ts;
  clock_gettime(CLOCK_REALTIME, &ts);
  return static_cast<int64_t>(ts.tv_sec) * 1000000000LL + ts.tv_nsec;
}

// Copies at most cap-1 bytes of src into dst and NUL-terminates it; a byte
// that would break the JSON line (quote, backslash, control) becomes '_'.
inline void CopyField(char* dst, size_t cap, const char* src, size_t len) {
  size_t n = len < cap - 1 ? len : cap - 1;
  for (size_t i = 0; i < n; i++) {
    unsigned char c = static_cast<unsigned char>(src[i]);
    dst[i] = (c == '"' || c == '\\' || c < 0x20) ? '_' : static_cast<char>(c);
  }
  dst[n] = '\0';
}

// Queues r. The caller must hold bessctl's mutex_ (single producer).
void Push(const TyRpcRec& r);

// Fills the fields known before the handler takes mutex_ (call it first thing
// in the handler). Ctx is grpc::ServerContext; a template keeps this header
// free of gRPC includes.
template <typename Ctx>
inline void BeginRec(TyRpcRec* r, const char* method, const std::string& name,
                     const std::string& cmd, const Ctx* server_ctx) {
  r->h_enter = NowNs();
  r->h_locked = 0;
  r->h_done = 0;
  r->errcode = 0;
  static thread_local uint32_t tid =
      static_cast<uint32_t>(syscall(SYS_gettid));
  r->tid = tid;

  r->rpc_id = 0;
  const auto& md = server_ctx->client_metadata();
  auto it = md.find("x-ty-rpc-id");
  if (it != md.end()) {
    const char* p = it->second.data();
    size_t len = it->second.size();
    uint64_t v = 0;
    for (size_t i = 0; i < len && p[i] >= '0' && p[i] <= '9'; i++) {
      v = v * 10 + static_cast<uint64_t>(p[i] - '0');
    }
    r->rpc_id = v;
  }

  CopyField(r->method, sizeof(r->method), method, std::char_traits<char>::length(method));
  CopyField(r->name, sizeof(r->name), name.data(), name.size());
  CopyField(r->cmd, sizeof(r->cmd), cmd.data(), cmd.size());
  const std::string peer = server_ctx->peer();
  CopyField(r->peer, sizeof(r->peer), peer.data(), peer.size());
}

// Declare right after the handler's lock_guard: it stamps h_locked now, and on
// every return stamps h_done, takes the error code from the response and
// pushes the record. Being declared after the lock_guard it is destroyed
// before it, i.e. while mutex_ is still held.
template <typename Resp>
class RpcScope {
 public:
  RpcScope(TyRpcRec* r, const Resp* resp) : r_(r), resp_(resp) {
    if (kTyLogEnabled) {
      r_->h_locked = NowNs();
    }
  }
  ~RpcScope() {
    if (kTyLogEnabled) {
      r_->h_done = NowNs();
      r_->errcode = resp_->error().code();
      Push(*r_);
    }
  }
  RpcScope(const RpcScope&) = delete;
  RpcScope& operator=(const RpcScope&) = delete;

 private:
  TyRpcRec* r_;
  const Resp* resp_;
};

}  // namespace tylog
}  // namespace bess

#endif  // BESS_TY_RPCLOG_H_
