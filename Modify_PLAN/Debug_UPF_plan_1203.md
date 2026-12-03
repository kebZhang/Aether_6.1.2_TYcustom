# Aether UPF：判断 UPF local 慢在 reader G 还是 bessd 的日志计划（2026-12-03）

状态：2026-12-03 已按本计划改完代码（未提交、未编镜像、未在集群上跑过）。下文行号是改代码之前的。和计划不同的地方：
- §2.3 做了，不是可选：rpc 行带 `g_id`（哪个规则 G）、`g_seq`（这个 G 里的第几个 RPC）、`g_start`（G 开始的时间）。原因：一个 addQER G 先后发上行、下行两个 RPC，第二个 RPC 的 `call_start − batch_start` 会把第一个 RPC 的整个来回算进"规则 G 调度"；有了 `g_id`/`g_seq`，第二个 RPC 从同一个 G 里前一个 RPC 的 `call_end` 算起。
- §4 P2：pfcpiface 原来没有地方调 `pfcplog.Flush()`，这次在收到 SIGTERM 时把 `pfcplog.Flush()` 和 `grpclog.Flush()` 都加上了（`pfcpiface/pfcpiface.go`）。
- 没做：P4（pfcplog 的 dropped 行）、§3.2 的 `GetPortStats` 打点、§7 第 3 条的开/关对比实验。
- 收集后改名：`cloudlab/K8s/rename.sh` 的文件列表加了 `UPF_grpc_log.txt`、`BESSD_rpc_log.txt`。

---

## 0. 要回答的问题和结论

**问题**：高负载时 UPF local 时间（PFCP_log rx 行的 `done − req_recv`，加上请求在内核缓冲里排队的时间）变长，原因是下面哪一个：

- **A. reader G 自己处理慢**：reader G 是每个 SMF 对端一个的读 G（`pfcpiface/conn.go:226` `Serve`），读包、解析、建会话、回包都在这一个 G 上串行执行；
- **B. bessd 处理下发的规则慢**：reader G 调 `upf.SendMsgToUPF` 后在 `GRPCJoin`（`pfcpiface/bess.go:1860`）上阻塞，等这次请求的全部规则 RPC 在 bessd 里执行完，所以 bessd 慢会拖慢 reader G。

**现有日志为什么分不开**：PFCP_log 的 UPF rx 行已经有 `fp_start` / `fp_done`，它们包住了 reader G 对 datapath 的调用（`messages_session.go:196/205/518/523/530/596/674`）。但这个窗口里混着 5 段时间：

1. 为每条规则起 G，等这些 G 被调度（Go 侧）；
2. grpc-go 客户端发送、loopback、bessd gRPC 服务端收包并派发给处理线程（传输）；
3. 在 bessd 全局锁 `mutex_`（`bess/core/bessctl.cc:1927`）上排队（bessd）；
4. `Module::RunCommand` 执行（bessd）；
5. 响应回传，加上 reader G 从 `GRPCJoin` 被唤醒（传输 + Go 侧）。

现有日志只记了窗口首尾，所以只能说"慢在 fp 窗口内还是窗口外"，不能说"慢在 bessd"。

**本计划**：再加 2 份日志，把 fp 窗口拆成上面 5 段：

| 日志 | 写在哪个进程 | 文件 | 记什么 |
|---|---|---|---|
| UPF_grpc_log | pfcpiface（容器 `pfcp-agent`） | `/tmp/UPF_grpc_log.txt` | ① 每次 `SendMsgToUPF` 一行 batch 行；② 每次 gRPC 调用一行 rpc 行（客户端视角） |
| BESSD_rpc_log | bessd（容器 `bessd`） | `/tmp/BESSD_rpc_log.txt` | 每次 `ModuleCommand` 一行：进入处理函数、拿到锁、执行完 |

两份日志通过 gRPC metadata 里的 `rpc_id` 一对一关联，再按时间和现有的 PFCP_log rx 行关联（§5）。

---

## 1. 和现有日志一样的规则（不增加时延，异步写入）

沿用 `Log_PLAN_1125.md` §2 的 R1–R9。这次涉及的几条：

**R1 开关**
- Go 侧：只读现有的 `NFs/upf/internal/accesslog/switch.go` 的 `const Enabled`，不新增 Go 开关。
- C++ 侧：bessd 不是 Go，读不到 `switch.go`，所以新增一个编译期常量 `constexpr bool kTyLogEnabled`（§3.1）。build 脚本把它当作第 10 个开关，要求和另外 9 个一致（§6）。
- 关闭时：Go 侧不装拦截器、不起 writer、不建 channel；C++ 侧不起 writer 线程、不分配环形缓冲，处理函数里的打点分支因为是常量被编译器删掉。

**R2/R4 热路径只做三件事：取时间戳、复制一个定长 Record、非阻塞入队**
- reader G 是串行点，batch 行在 reader G 上产生，所以 reader G 上只取两次时间、放一个定长 Record 进队列，JSON 由 writer 拼（同 pfcplog）。
- rpc 行在每条规则的 G 上产生。这些 G 不是串行点，但 reader G 要等它们全部结束，所以同样只放定长 Record，不在这里拼 JSON。
- bessd 处理函数里只取 `clock_gettime`、把定长 struct 拷进环形缓冲，不调用 glog / snprintf / 文件 I/O。

**R3 单写者**
- Go：一个 writer goroutine，bufio 256 KiB，每 200 ms flush，不 fsync（同 pfcplog）。
- C++：一个 writer 线程，每 200 ms 醒一次，把环形缓冲里的记录拼成 JSON 写进 `FILE*`（`setvbuf` 1 MiB），然后 `fflush`，不 fsync。

**队列满时丢弃并计数，绝不阻塞**
- 计数增加时，writer 写一行 `{"event":"dropped","total":N}`。现有 pfcplog 的 `Dropped()` 没有地方读出，这次顺便给 pfcplog 加同样的一行（§4 P4，可选）。

**时间格式**：两边都写 RFC3339Nano UTC，和 PFCP_log、HTTP_log 一样。bessd 和 pfcpiface 在同一个 pod、同一台机器上，C++ 用 `CLOCK_REALTIME`，和 Go 的 `time.Now().UnixNano()` 是同一个时钟，可以直接相减。

---

## 2. pfcpiface 侧：UPF_grpc_log（Go）

新包 `NFs/upf/internal/grpclog`，写法照搬 `internal/pfcplog/pfcplog.go`（定长 Record、`1<<13` 队列、单 writer、`Now()`/`Log()`/`Flush()`）。环境变量 `UPF_GRPC_LOG_PATH` 可覆盖路径。

### 2.1 batch 行：每次 `SendMsgToUPFWithCompletion` 一行

位置：`pfcpiface/bess.go` 的 `SendMsgToUPFWithCompletion`（:169）。

| 字段 | 取点 |
|---|---|
| `batch_id` | 进程内自增（`atomic.Uint64`） |
| `method` | add / mod / del（`upfMsgType`） |
| `calls` | `len(pdrs)+len(fars)+len(qers)`（:186），也就是起了几个 G |
| `batch_start` | :190 建 ctx 之前，也就是第一个规则 G 被起之前 |
| `join_done` | :234 `GRPCJoin` 返回之后 |
| `completed`、`succeeded` | `GRPCJoin` 的两个返回值；`completed=false` 表示撞到 1 s `Timeout`（`conn.go:28`） |

- `batch_id` 用 `context.WithValue` 放进 :190 的 ctx。这个 ctx 会传给每个规则 G，再传到 gRPC 调用，所以 rpc 行能带上 `batch_id`。这是 reader G 上唯一多出来的一次小分配（一个 ctx 节点）。
- 打在 bess 对象里而不是调用点，是因为一次 PFCP 请求可能调好几次 `SendMsgToUPF`（Modification 有 :530 和 :596 两次，回滚还有 :518/:523），batch 行能把它们分开。

### 2.2 rpc 行：每次 gRPC 调用一行（客户端拦截器）

位置：`pfcpiface/bess.go:981` `grpc.NewClient(...)`。在 `accesslog.Enabled` 时追加 `grpc.WithUnaryInterceptor(grpclog.UnaryInterceptor)`。

pfcpiface 发往 bessd 的所有 RPC 都走这一条连接，所以一处拦截器就覆盖了：
- 规则下发：`pdrLookup`（`processPDR` :1113）、`farLookup`（`processFAR` :1462）、QoS 表（`processQER` :1773，一个 addQER G 里上下行各一次）、`gtpuPathMonitoring`（默认关）；
- 和规则无关但也拿 bessd 全局锁的 RPC：`get_summary` / `flip`（Prometheus 抓 `SessionStats` 时，:571）、`GetPortStats`（:298）。这些不属于任何 batch，`batch_id=0`。

拦截器里做的事：

```text
id := rpcSeq.Add(1)
ctx = metadata.AppendToOutgoingContext(ctx, "x-ty-rpc-id", strconv.FormatUint(id, 10))
rec.CallStart = Now()
err := invoker(ctx, method, req, reply, cc, opts...)
rec.CallEnd = Now()
grpclog.Log(rec)   // 定长 Record，非阻塞
```

| 字段 | 取点 |
|---|---|
| `rpc_id` | 上面的 `id`，同时作为 metadata `x-ty-rpc-id` 发给 bessd |
| `batch_id` | 从 ctx 取，没有就是 0 |
| `method` | gRPC 方法名的最后一段（ModuleCommand / GetPortStats …） |
| `name`、`cmd` | `req` 是 `*pb.CommandRequest` 时取 `Name`、`Cmd`（只复制字符串头，不分配） |
| `call_start` | 调 `invoker` 之前 |
| `call_end` | `invoker` 返回之后 |
| `grpc_code` | `status.Code(err)` |

**开销**：`AppendToOutgoingContext` 和 `FormatUint` 会分配内存，HEADERS 帧多一个字段，每次调用约 1 µs。一次 Est 的 10 个 RPC 是并行发的，所以 fp 窗口大约多 1–2 µs。这部分开销用 §7 的开/关对照量出来。不用 metadata 就无法和 bessd 行一一对应：同一个 batch 里两条 PDR 的 `name`/`cmd` 完全相同。

### 2.3 （可选）规则 G 的开始时间

`call_start − batch_start` 包括 3 部分：起 G、等调度、在 G 里构造 protobuf 参数（`anypb.New`）。如果这一段很大，需要再拆，就在 6 个规则 G 的第一行（`addPDR` :1132、`delPDR` :1205、`addQER` :1260、`delQER` :1397、`addFAR` :1522、`delFAR` :1580）取 `g_start`，经 ctx 传给拦截器写进 rpc 行。第一轮先不加。

---

## 3. bessd 侧：BESSD_rpc_log（C++）

### 3.1 新文件

`NFs/upf/bess/core/ty_rpclog.h` 和 `ty_rpclog.cc`。`bess/core/Makefile:258` 用 `$(wildcard *.cc)` 收集 core 下的源文件，新 `.cc` 会被自动编译，Makefile 不用改。

```cpp
// TYcustom log switch of bessd [logON 1203]; must equal
// NFs/upf/internal/accesslog/switch.go (build_aether_images.sh checks it).
constexpr bool kTyLogEnabled = true;

struct TyRpcRec {          // 定长，无指针
  uint64_t rpc_id;         // 0 = 调用方没带 x-ty-rpc-id（routectl、bessctl web 等）
  int64_t  h_enter, h_locked, h_done;   // CLOCK_REALTIME ns
  int32_t  errcode;        // response->error().code()
  uint32_t tid;            // gettid()
  char     method[16];     // "ModuleCommand"、"GetPortStats" …
  char     name[32];       // 模块名，截断
  char     cmd[16];        // add / delete / get_summary …
  char     peer[48];       // ServerContext::peer()，截断，用来区分 pfcpiface / routectl / web
};
```

- 环形缓冲：`1<<14` 条（约 2.5 MiB）。按 700 会话/s × 10 RPC 估算，200 ms 产生约 1400 条，够用。
- **单生产者**：入队放在**还持有 `mutex_` 的时候**。所有打点的处理函数都拿同一把 `mutex_`，所以同一时刻只有一个生产者，环形缓冲用单生产者单消费者无锁队列（两个 `std::atomic<uint64_t>` 下标）就够了，不用另加锁。代价是持锁时间多一次约 160 B 的 memcpy（几十 ns），和 `RunCommand` 的 µs 级耗时相比可以忽略。
- 满了丢弃，`dropped` 原子计数。
- writer 线程：第一次入队时用 `std::call_once` 起一个 detached `std::thread`，循环 `usleep(200ms)` → 取出所有记录 → `snprintf` 拼 JSON → `fwrite` → `fflush`；`dropped` 有变化时写 `{"event":"dropped","total":N}`。这个线程由 gRPC 处理线程创建，继承的是非 worker 线程的 CPU 亲和性，不会占到数据面 worker 的核。
- 文件路径：`/tmp/BESSD_rpc_log.txt`，环境变量 `BESSD_RPC_LOG_PATH` 可覆盖。`O_APPEND`，打不开就只消费不写，不影响 bessd。

### 3.2 打点位置

`bess/core/bessctl.cc:1764` `ModuleCommand`：

```cpp
Status ModuleCommand(ServerContext* ctx, const CommandRequest* request,   // 给形参起名 ctx
                     CommandResponse* response) override {
  int64_t h_enter = kTyLogEnabled ? ty_now_ns() : 0;          // [logON 1203]
  uint64_t rpc_id = kTyLogEnabled ? ty_rpc_id(ctx) : 0;       // 在锁外解析 metadata
  std::lock_guard<std::recursive_mutex> lock(mutex_);
  int64_t h_locked = kTyLogEnabled ? ty_now_ns() : 0;         // [logON 1203]
  ...（原有代码；两个提前 return 的错误分支也要记一行，h_done 取 return 前）
  *response = m->RunCommand(request->cmd(), request->arg());
  if (kTyLogEnabled) ty_rpclog_push(...h_done = ty_now_ns()...);   // 仍持锁，单生产者
  return Status::OK;
}
```

- `ty_rpc_id(ctx)`：在 `ctx->client_metadata()` 里找 `x-ty-rpc-id`，用 `strtoull` 解析；找不到返回 0。它在锁外执行，不增加持锁时间。
- **可选，第二轮再做**：`GetPortStats`（`bessctl.cc:1129`）同样加 `h_enter/h_locked/h_done`。不加的话，从 Go 侧 rpc 行仍能看到它什么时候发起，但看不到它实际持锁多久。

### 3.3 这一侧拿不到的

- `h_enter` 是 gRPC 服务端处理线程已经拿到请求之后的时间。请求在 gRPC 服务端排队等线程的时间（服务端 `MAX_POLLERS=1`，`bessctl.cc:1948`）落在 Go `call_start` → `h_enter` 这一段里，和网络传输分不开。如果这一段很大，下一步看 bessd 的 gRPC 线程数和这些线程的 CPU（§8）。
- routectl（`route_control.py`）和 web 容器（`bessctl http`）也是 bessd 的 gRPC 客户端，Go 拦截器看不到它们。bessd 行里它们的 `rpc_id=0`，可以按 `peer` 区分。它们同样拿 `mutex_`，所以会体现在别的 RPC 的锁等待里。

---

## 4. 实施步骤

| 步骤 | 内容 | 文件 |
|---|---|---|
| P1 | 新建 `internal/grpclog`（Record、队列、writer、`UnaryInterceptor`、batch 的 ctx key） | `NFs/upf/internal/grpclog/grpclog.go` |
| P2 | `grpc.NewClient` 加拦截器（:981）；`SendMsgToUPFWithCompletion` 加 batch_id ctx 和 batch 行（:190、:234）；SIGTERM 时 `grpclog.Flush()`，放在现有 `pfcplog.Flush()` 旁边 | `NFs/upf/pfcpiface/bess.go`、`cmd/pfcpiface/main.go` |
| P3 | 新建 `ty_rpclog.{h,cc}`；`ModuleCommand` 加打点（含 2 个错误分支） | `NFs/upf/bess/core/ty_rpclog.{h,cc}`、`bess/core/bessctl.cc` |
| P4 | （可选）pfcplog writer 也写 dropped 行 | `NFs/upf/internal/pfcplog/pfcplog.go` |
| P5 | build 脚本：开关检查从 9 个扩到 10 个（§6） | `Update_Aether/build_aether_images.sh` |
| P6 | 收集脚本：加 2 个文件（§6） | `cloudlab/K8s/Deploy_Aether/collect_HTTPDBAMFPFCPlog_Aether.sh` |

所有新增或改动的代码都标 `[logON 1203]`，和现有日志代码一样。Go 侧不新增依赖：`grpc`、`grpc/metadata`、`grpc/status` 都在 go.mod 现有的 grpc v1.85 里。C++ 侧只用 grpc++ 的 `ServerContext` 和标准库。

---

## 5. 怎么分析（和 PFCP_log 关联）

### 5.1 关联

1. **rpc 行 ↔ bessd 行**：按 `rpc_id` 一对一。只在 bessd 行里出现的（`rpc_id=0`）是 routectl/web 等其他客户端的 RPC。
2. **rpc 行 ↔ batch 行**：按 `batch_id`。
3. **batch 行 ↔ PFCP_log UPF rx 行**：按时间，条件是 `fp_start ≤ batch_start ≤ fp_done`，并且 msg 是 Est/Mod/Del。
   - 现在只有一个 SMF 对端，reader G 一次只处理一个请求，所以这个关联是唯一的。
   - 会话请求以外也会调 `SendMsgToUPF`：连接关闭时批量删会话（`conn.go:295`）、Session Report Response（`messages_session.go:828`）。这些 batch 落不进任何 rx 行的 fp 窗口，自然会被排除。
   - 如果以后有多个对端，要在 batch 行里加对端地址，或者把 batch_id 写回 PFCP rx 行。

### 5.2 每个会话请求的拆分

对一条 rx 行（以 Est 为例，1 个 batch，7 个规则 G，10 个 RPC）：

| 段 | 计算 | 归属 |
|---|---|---|
| reader G 自身 | (`done` − `req_recv`) − Σ每个 batch 的(`join_done` − `batch_start`) | **reader G** |
| 规则 G 调度 | 每个 rpc 的 `call_start` − `batch_start` | Go 侧（pfcpiface） |
| 去程传输 | `h_enter` − `call_start` | 传输（含 bessd gRPC 服务端派发） |
| 锁等待 | `h_locked` − `h_enter` | **bessd** |
| 执行 | `h_done` − `h_locked` | **bessd** |
| 回程传输 | `call_end` − `h_done` | 传输 |
| join 唤醒 | `join_done` − max(`call_end`) | Go 侧（reader G 被唤醒） |

- 10 个 RPC 是并行的，batch 的时间由最后完成的那个决定，所以按"关键路径上的那个 RPC"（`call_end` 最大的）分段，不能直接把 10 个加起来。
- 锁等待还要分来源：等的是同一 batch 的兄弟 RPC（同一会话内部串行），还是别的 RPC（stats、routectl）。在 bessd 行里按 `h_locked` 排序，看前一个持锁者是谁就知道。

### 5.3 判定

高负载（RQ 到拐点及以上）和低负载对比，看哪一段随负载增长：

| 现象 | 结论 |
|---|---|
| reader G 自身那段随负载涨，或占 `done − req_recv` 的大头 | **A：reader G 慢**（pfcpiface 的 Go 处理，或它抢不到 CPU） |
| 锁等待 + 执行占大头，或随负载涨 | **B：bessd 慢**。锁等待涨看是谁持锁；执行涨看是哪个模块（`name`）、表大小有没有影响 |
| 规则 G 调度、join 唤醒占大头 | 慢在 pfcpiface 的 Go 调度，不是 bessd。归到 A 这一侧（pfcpiface 进程） |
| 去程/回程传输占大头 | 两者都不是，是 gRPC 通信或 bessd gRPC 线程派发。看 §8 |
| 各段都不涨，只有内核缓冲排队涨 | 单次处理时间不变，reader G 已经饱和，吞吐上限 ≈ 1 ÷ 单次处理时间；单次处理时间里哪段最大，就优化哪段 |

---

## 6. 构建、部署、收集

**构建**
- `Update_Aether/build_aether_images.sh` 本来就会构建 `upf-bess` 和 `upf-pfcp`，这次两个都要重新构建。
- 改了 `bess/` 下的文件，Dockerfile `COPY bess .`（`NFs/upf/Dockerfile:35`）之后的层都会重跑，bessd 要整个重新编译，比只改 Go 慢很多。builder 阶段（依赖安装）不受影响，仍然用缓存。
- 开关检查加第 10 项：从 `NFs/upf/bess/core/ty_rpclog.h` 读 `constexpr bool kTyLogEnabled = true|false;`，和 9 个 `switch.go` 一起打印，不一致就退出。tag 仍然不自动加后缀。

**部署**：`apply_aether_images.sh` 不用改。

**收集**：`collect_HTTPDBAMFPFCPlog_Aether.sh` 加两项，`collect` 和 `clear` 都要处理：

| 文件 | kubectl exec 目标 |
|---|---|
| `/tmp/UPF_grpc_log.txt` | `upf-0 -c pfcp-agent` |
| `/tmp/BESSD_rpc_log.txt` | `upf-0 -c bessd` |

每次 run 之前先 `clear`。bessd writer 每 200 ms 才落盘一次，所以负载结束后至少等 1 s 再收集。

---

## 7. 验证

1. **完整性**：Est 的 batch 行 `calls=7`，对应 rpc 行 10 条，每条 rpc 行都能按 `rpc_id` 找到 bessd 行；dropped 行不存在或 `total=0`；`completed=false` 的 batch 单独统计。
2. **时间顺序**：每个 RPC 都满足 `batch_start ≤ call_start ≤ h_enter ≤ h_locked ≤ h_done ≤ call_end ≤ join_done`。有违反的说明时钟或打点位置有问题。
3. **开销**：按 R9，同一份代码，10 个开关全开和全关各构建一套镜像（tag 自己区分），同样负载各跑一次，比较 PacketRusher 侧的 PDU 会话建立时延。全关时没有任何 TYcustom 日志，所以只能用 PacketRusher 的时间比较。
4. **低负载冒烟**：先用几个 UE 跑一次，确认三份日志都能关联起来，再上高负载。

---

## 8. 日志之外的辅助手段（同一时间窗采集，不改代码）

- pfcpiface 的 Go trace：`:6060/debug/pprof/trace`（`cmd/pfcpiface/debug_6060.go`），看规则 G 和 reader G 是在等调度还是在等网络，和 §5.2 的 Go 侧几段互相印证。
- bessd 线程 CPU：`pidstat -t -p $(pidof bessd) 1`。重点看 gRPC 处理线程（不是数据面 worker 线程，worker 在轮询，本来就是 100%）。如果"去程传输"段大，同时看 bessd gRPC 线程数是否始终只有 1 个在干活。
- 当前部署 `resources.enabled: false`（`cloudlab/K8s/Deploy_Aether/aether-sdcore-values.yaml:24`），bessd 和 pfcp-agent 都没有 CPU 限额，所以不用考虑 CFS 限流。如果以后打开限额（chart 默认 bessd 2 核、pfcp-agent 256m），要先排除限流。

---

## 9. 本计划不做的

- 内核收包时间戳（`SO_TIMESTAMPNS`）：只影响"请求在 reader G 前排队多久"，和 A/B 的判定无关。要用时可以在 `conn.go:242` 把 `Read` 改成 `ReadMsgUDP` 取控制信息，标准库 `syscall` 就够。
- bessd gRPC 服务端内部（请求在完成队列里等线程）的打点：要改 grpc++ 或加 C++ 服务端拦截器，第一轮先用 §8 的线程 CPU 判断。
- 数据面 worker 的任何打点：PFCP 下发的规则命令都是 `THREAD_SAFE`，不暂停 worker，不在这条路径上。
