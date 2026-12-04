# Aether UPF：给每条规则 RPC 加"到达 bessd"和"回复到达 Go"两个点（2026-12-04）

状态：2026-12-04 已按本计划改完代码（未提交、未编镜像、未在集群上跑过）。接在 `Debug_UPF_plan_1203.md` 之后，只改 pfcpiface（Go），bessd 不改。下文行号是写计划时的。

改动文件：`NFs/upf/internal/grpclog/wire.go`（新）、`internal/grpclog/grpclog.go`、`pfcpiface/bess.go`、`go.mod`（x/net 改为直接依赖）。和计划不同或计划没写到的地方：
- `rsp_end` 除了 `trailers` / `rst`，还可能是 `data`（回复以带 END_STREAM 的 DATA 帧结束，gRPC 正常不会出现）和 `cancel`（pfcpiface 发了 RST_STREAM，调用被取消；这时没有 `rsp_arrive`）。
- §3 的"放不下才分配切片"改成了：一次 Write/Read 的事件或 header 字节超过一个 Record 的容量（16 个事件 / 512 字节），就多入队一个 Record，热路径完全不分配。
- 按 2026-12-04 的讨论，没有加 panic 保护（recover）、writer 里待配对的 stream 也不按时间清理；wire 记录和现有记录共用同一个队列，writer 仍然来一条唤醒一次。
- 本地验证（临时测试，已删除）：交叉编译成 linux 测试程序在 WSL 里跑，本地 gRPC 服务端 + `Dial` + 拦截器，2000 个并发调用，加 1 个 40 KB header（HEADERS+CONTINUATION，跨多个 Record）和 1 个出错回复（只有 trailers）。默认读路径（`ReadOnReady` 被调用）和关掉 readyreader 的 bufio 路径都是 2002 个调用全部有 wire 行，`call_start ≤ req_arrive ≤ rsp_arrive ≤ call_end` 无违反，没有 hpack_error / dropped 行。

---

## 0. 要回答的问题

**问题**：每个 PFCP Session Establishment 有 3 个 QER 规则 G 要发第二次 RPC（`g_seq=2`）。这些 G 必须等第一次 RPC 返回才能发第二次，这里叫"折返"。核心问题是：**折返有没有让 bessd 出现空档期**，即 bessd 手里没有任何规则可处理，只能等折返结束。

**现有日志为什么回答不了**：现在每条规则 RPC 有 5 个时间点：

| 点 | 进程 | 含义 |
|---|---|---|
| `call_start` | pfcpiface | 客户端拦截器调 `invoker()` 之前 |
| `h_enter` | bessd | `ModuleCommand` handler 第一行，拿 `mutex_` 之前 |
| `h_locked` | bessd | 拿到 `mutex_` |
| `h_done` | bessd | handler 处理完，仍持锁 |
| `call_end` | pfcpiface | `invoker()` 返回之后 |

`call_start` → `h_enter` 里混着两件事：
- Go 端：protobuf 序列化、HTTP/2 封帧、loopy writer 攒批后写 socket；
- bessd 端：gRPC 层读 socket、解析、派发、每条 RPC 新开一个线程。

所以对"已发起、还没进 handler"的规则，分不清它还在 Go 端（bessd 真空闲），还是已经在 bessd 手里（bessd 不空闲）。1203 数据只能给出上下界：折返确定造成的空档占浅红段 0.6–1.4%，最坏情况约 36%。

`h_done` → `call_end` 也一样，混着 bessd 回复序列化发送和 Go 端接收交付。

---

## 1. 新增的两个点

**`req_arrive`：这条规则请求的最后一个字节被 Go 写进 Go↔bessd TCP 连接的时刻**，也就是那次 `write` 系统调用返回的时刻。
- 两边在同一个 pod 里走 loopback（BESSD_rpc_log 的 peer 是 `127.0.0.1`，`pfcpiface/bess.go:89` 默认 `localhost:10514`）。`write` 返回时字节已经在内核里，bessd 的 socket 几 µs 内可读。所以 `req_arrive` 可以当作"请求完整到达 bessd"。
- 它之前，请求在 Go 端；它之后，请求在 bessd 手里，等 bessd gRPC 层读取和派发。

**`rsp_arrive`：这条规则回复的最后一个字节被 Go 的 gRPC 读 goroutine 从连接上读到的时刻**，也就是那次 `read` 系统调用返回的时刻。
- 注意不是"回复到达 Go 这边内核"的时刻。如果字节早已在内核里、读 goroutine 被调度晚了，这段延迟算在 `h_done` → `rsp_arrive` 里。

**"最后一个字节"怎么认**（一条规则 RPC 在连接上是一个 HTTP/2 stream）：
- 请求：带 END_STREAM 标志的 DATA 帧（grpc-go unary 调用的请求最后一帧）。
- 回复：带 END_STREAM 标志的帧，正常是 trailers HEADERS 帧；出错时可能是只有 trailers 的 HEADERS 帧，或 RST_STREAM 帧。
- 一次 `write`/`read` 里可能装着好几条规则的帧，一条规则的帧也可能分在几次 `write`/`read` 里，一个帧还可能被拆在两次 `read` 里。所以要逐帧解析，每条规则取"它的结束帧的最后一个字节"所在的那次 `write`/`read`。

**加上后每条规则的时间线**：

`call_start` → `req_arrive` → `h_enter` → `h_locked` → `h_done` → `rsp_arrive` → `call_end`

| 区间 | 含义 |
|---|---|
| `call_start` → `req_arrive` | Go 端序列化、封帧、loopy writer 攒批写出 |
| `req_arrive` → `h_enter` | 请求已在 bessd，等 bessd gRPC 层读取、解析、派发、开线程 |
| `h_enter` → `h_locked` | 等 bessd `mutex_` |
| `h_locked` → `h_done` | bessd 执行规则 |
| `h_done` → `rsp_arrive` | bessd 回复序列化、发送，加上 Go 读 goroutine 被调度去读 |
| `rsp_arrive` → `call_end` | Go 端解析回复、交给 rule G、rule G 被唤醒 |

---

## 2. 实现：包装 pfcpiface 到 bessd 的那条连接

### 2.1 接入点

`pfcpiface/bess.go:1009-1014` 建 gRPC 客户端的地方。在 `grpclog.Enabled` 时（和现有拦截器同一个开关）追加：

```go
dialOpts = append(dialOpts, grpc.WithContextDialer(grpclog.Dial)) // [logON 1204]
```

`grpclog.Dial(ctx, addr)` 用和 grpc-go 默认拨号一样的 `net.Dialer`（`KeepAlive: -1`，`Control` 里设 `SO_KEEPALIVE=1`，见 grpc `internal/tcp_keepalive_unix.go:36`）拨出 `*net.TCPConn`，再包成 `*wireConn` 返回。每条连接一个自增 `conn_id`。grpc 重连时会再调 `Dial`，新连接有新的 `conn_id` 和独立的解析状态。

新代码放在 `NFs/upf/internal/grpclog/wire.go`，和现有 `grpclog.go` 共用队列和 writer goroutine。

### 2.2 写方向：`wireConn.Write`

grpc-go 对这条连接的写只发生在两处：建连时写 client preface 和首个 SETTINGS（构造函数里），之后全部由 loopy writer goroutine 经 `bufWriter` 调 `conn.Write`（grpc `internal/transport/http_util.go:333/377`）。同一时刻只有一个写者，所以写方向的解析状态不用加锁。

```text
n, err := c.TCPConn.Write(b)
t := time.Now().UnixNano()            // 每次 Write 只取一次时间
逐帧扫描 b[:n]（跨 Write 的半个帧头/帧体用小状态机续上；开头跳过 24 字节 client preface）
  HEADERS / CONTINUATION 帧：把 header block 片段原样拷进 Record（不在这里做 HPACK 解码）
  DATA 帧且带 END_STREAM：记一个 (stream_id, 请求结束) 事件
  RST_STREAM：记一个 (stream_id, 客户端取消) 事件
本次 Write 有事件就入队一个 Record（每次 Write 最多入队一次）
```

### 2.3 读方向：`wireConn.ReadOnReady`（必须做，否则看不到读）

grpc-go 1.85 默认不调 `net.Conn.Read`。环境变量 `GRPC_GO_EXPERIMENTAL_HTTP_FRAMER_READ_BUFFER_POOLING` 默认开（grpc `internal/envconfig/envconfig.go:143`），读 goroutine 走 `readyreader`：对 `*net.TCPConn` 取 `SyscallConn()`，等 fd 可读后直接 `syscall.Read`（`internal/transport/http_util.go:432`、`readyreader/ready_reader.go:68-135`）。

`readyreader.NewNonBlocking` 第一步是 `r.(Reader)` 类型断言，`Reader` 只有一个方法：

```go
ReadOnReady(bufSize int, pool mem.BufferPool) (*[]byte, int, error)
```

Go 接口按方法集匹配，`wireConn` 只要实现同签名的方法（`mem` 是 grpc 公开包 `google.golang.org/grpc/mem`），grpc 就会用它，读路径和现在一样，仍然是"等可读 → 从池里取 buffer → syscall.Read"。实现照抄 `nonBlockingReader.ReadOnReady`（`ready_reader.go:109-135`，约 30 行，用 `c.TCPConn.SyscallConn()` 的 `raw.Read`），读到 n>0 字节后：

```text
t := time.Now().UnixNano()
逐帧扫描这 n 字节（同样用状态机处理跨 read 的半个帧）
  带 END_STREAM 的 HEADERS 或 DATA 帧、RST_STREAM 帧：记一个 (stream_id, 回复结束) 事件
有事件就入队一个 Record
```

读方向只需要帧头里的 stream id 和标志位，不需要 HPACK 解码（stream id 到 rpc_id 的映射从写方向得到）。

同时覆盖 `Read`，做同样的解析。这样即使有人把上面的环境变量关掉、grpc 退回 `bufio.NewReaderSize(conn)`，也照样能记录。

**为什么不能只包写方向**：只要连接的类型不是 `*net.TCPConn`，`NewNonBlocking` 的类型检查就会失败，grpc 退回 bufio 读路径（`http_util.go:437`）。实现 `ReadOnReady` 有两个作用：一是保持现有读路径不变，二是读方向能打点。

### 2.4 stream id → rpc_id：在 writer goroutine 里做 HPACK 解码

现有拦截器已经把 `rpc_id` 作为 metadata `x-ty-rpc-id` 放进每个请求的 HEADERS 帧（`internal/grpclog/grpclog.go` `UnaryInterceptor`）。HEADERS 帧是 HPACK 压缩的，依赖连接级的动态表，必须按写出顺序解码这条连接上的全部 header block。

- 热路径只拷 header block 原始字节，解码放在现有的 writer goroutine 里。写方向只有一个生产者，入队顺序就是写出顺序。
- writer 为每个 `conn_id` 维护一个 `hpack.Decoder`（`golang.org/x/net/http2/hpack`，已经在 go.mod 里，v0.59.0 indirect，改为直接依赖）。动态表上限用 `SetAllowedMaxDynamicTableSize` 放大（例如 64 KiB），接受 grpc 编码器发出的任何表大小更新。CONTINUATION 片段拼到 END_HEADERS 再解码。
- 解出 `x-ty-rpc-id` 后，记住 `(conn_id, stream_id) → rpc_id`。
- 写方向和读方向是两个生产者，进同一个队列，**入队顺序不保证因果顺序**。loopy writer `Write` 返回后、入队前如果被抢占，读方向的"回复结束"可能先进队。所以 writer 按 `(conn_id, stream_id)` 把请求侧和回复侧都到齐了再输出一行。
- HPACK 解码一旦出错（例如热路径丢了记录，见 §3），这条连接后面的 header block 都解不出来。writer 写一行 `{"event":"hpack_error","conn_id":N}`，并停止输出这条连接的 wire 行。

### 2.5 输出：UPF_grpc_log 新增 `kind:"wire"` 行

写进现有的 `/tmp/UPF_grpc_log.txt`，每条规则 RPC 一行，按 `rpc_id` 和现有 rpc 行、BESSD_rpc_log 行一一对应：

| 字段 | 含义 |
|---|---|
| `rpc_id` | 从 HEADERS 里解出的 `x-ty-rpc-id` |
| `conn_id`、`stream_id` | 哪条连接、哪个 HTTP/2 stream |
| `req_arrive` | §1 定义，RFC3339Nano UTC |
| `rsp_arrive` | §1 定义，RFC3339Nano UTC |
| `rsp_end` | `trailers` / `rst`，表示回复以哪种帧结束 |

不把这两个点并进现有 rpc 行。rpc 行由拦截器在 `call_end` 时入队，而 `req_arrive` 是 writer 解码 HPACK 后才知道的，硬并要让 writer 缓存 rpc 行，没有必要。

---

## 3. 开销和规则（沿用 Log_PLAN_1125 §2 / Debug_UPF_plan_1203 §1）

**开关**：只看 `NFs/upf/internal/accesslog/switch.go` 的 `const Enabled`。关闭时不加 `WithContextDialer`，连接就是原来的 `*net.TCPConn`，代码路径和改之前完全一样。

**热路径做的事**，在 loopy writer 和读 goroutine 上，这两个 G 被所有规则 RPC 共用、串行执行，所以开销在关键路径上：
- 每次 `write`/`read` 取一次时间（几十 ns）；
- 每个帧扫 9 字节帧头（几 ns 到几十 ns）；
- 写方向拷贝 HEADERS 帧的 header block。首次之后，gRPC 请求的 header block 大多是索引引用，几十字节；
- 每次 `write`/`read` 最多入队一个定长 Record（非阻塞，满了丢弃计数）。

估计每条规则 RPC 增加不到 1 µs，按一个 Est 10 条规则算不到 10 µs。对比 1203 数据：bessd 派发每条约 70–140 µs，浅红段 1.2–1.6 ms。这是按操作类型估的，没有实测；按 `no-onoff` 原则，不做开/关对比实验。

**Record 不分配内存**：Record 里放一个定长数组装事件（每个事件是 stream_id、类型、header block 在缓冲里的偏移和长度）和一个定长 header block 缓冲。只有放不下时才分配一个切片，例如首个请求的完整 header block，或者一次 `write` 带了特别多的帧。

**丢记录的影响**：读方向丢了只缺几行 wire 行；写方向丢了会让这条连接的 HPACK 解码从此失败（§2.4）。所以写方向队列满时也照样丢弃、不阻塞，但 writer 必须写 `hpack_error` 和 `dropped` 行，分析时据此判断数据是否可用。

**bessd 不改**：`h_enter`/`h_locked`/`h_done` 不受影响。

---

## 4. 分析方法

### 4.1 折返造成的 bessd 空档（核心问题）

对每个 Est 的每个 QER 第二次 RPC：
- 折返窗口 W = [同一个 G 第一次 RPC 的 `h_done`，第二次 RPC 的 `req_arrive`]。从 bessd 的角度看，第二次 RPC 在 `req_arrive` 才到达；
- 在 W 内，统计"没有任何 RPC（任意 Est）处在 [`req_arrive`, `h_done`) 之间"的时间。

这段时间就是**折返造成的 bessd 空档**，不再是上下界。按 Est 汇总：每个 Est 的空档时长、出现空档的 Est 占比、占浅红段的比例，按 RQ 对比。

### 4.2 浅红段（第一条规则 `h_enter` → 最后一条 `h_done`）按状态拆分

逐时刻按优先级分类，统计每类时长：
1. 有 handler 在执行（`h_locked`→`h_done`）；
2. 有 handler 在等锁（`h_enter`→`h_locked`）；
3. 有 RPC 已到达 bessd 但未进 handler（`req_arrive`→`h_enter`）：**bessd gRPC 层**；
4. 有 RPC 已发起但未到达 bessd（`call_start`→`req_arrive`）：**Go 端发送**；
5. 以上都没有：本 Est 没有在途的规则。

1203 数据里"已发起未进 handler"的约 83%，会被拆成第 3 类和第 4 类。

### 4.3 `UPF_internal_analysis.py` 的 stack 图

现有段 "1st gRPC call → bessd starts 1st rule" 可以再用第一条到达的 `req_arrive` 拆成两段；橙色段 "bessd done last rule → rule G got last resp" 可以用最后一条的 `rsp_arrive` 拆成两段。图怎么拆，等数据出来再定。

---

## 5. 验证

1. **完整性**：每条 rpc 行（`batch_id≠0`）都有且只有一条 wire 行（按 `rpc_id`）；没有 `hpack_error` 行；`dropped` 行不存在或 `total=0`。
2. **时间顺序**：每条 RPC 满足 `call_start ≤ req_arrive ≤ h_enter`、`h_done ≤ rsp_arrive ≤ call_end`。`req_arrive ≤ h_enter` 是因果约束（bessd 不可能在字节写出之前进 handler）。违反的话，说明帧解析或流映射有错，或者 `write` 返回前 bessd 就已经读到并进了 handler（loopback 上可能发生，差值应在几 µs 内）。
3. **连接数**：正常只有 1 个 `conn_id`。出现多个说明 grpc 重连过，要看重连时间点。
4. **低负载冒烟**：先用几个 UE 跑，确认 wire 行能和 rpc 行、bessd 行对上，再跑 RQ100–600。

---

## 6. 构建、部署、收集

| 步骤 | 内容 | 文件 |
|---|---|---|
| P1 | 新建 `wire.go`：`Dial`、`wireConn`（`Write`、`ReadOnReady`、`Read`）、帧扫描状态机、wire Record | `NFs/upf/internal/grpclog/wire.go` |
| P2 | writer goroutine 处理 wire Record：每连接 HPACK 解码、按 stream 配对、写 wire 行和 `hpack_error` 行 | `NFs/upf/internal/grpclog/grpclog.go` |
| P3 | `grpc.NewClient` 追加 `grpc.WithContextDialer(grpclog.Dial)` | `NFs/upf/pfcpiface/bess.go:1009-1014` |
| P4 | `golang.org/x/net` 改为直接依赖（`go mod tidy`） | `NFs/upf/go.mod` |

- 新增和改动的代码标 `[logON 1204]`。
- 只改 Go，`bess/` 下不动。Dockerfile 的 `bess-build` 阶段（`COPY bess .`，`NFs/upf/Dockerfile:35`）应该能命中缓存，主要重编的是 pfcpiface。build 脚本仍会出 upf-bess 和 upf-pfcp 两个镜像。
- 部署：`apply_aether_images.sh` 不用改。
- 收集：wire 行在现有 `UPF_grpc_log.txt` 里，`collect_HTTPDBAMFPFCPlog_Aether.sh` 不用改。

---

## 7. 本计划不做的

- **bessd 内部的到达时间**：bessd 用 gRPC C++ sync server，读 socket 到派发都在库内部，handler 和 server interceptor 都在派发之后，打点约等于 `h_enter`。要在库里打点就得改并重编 libgrpc++（`bess/env/build-dep.yml` 用的是系统包 `libgrpc++-dev`）。loopback 下 `req_arrive` 已经足够区分 Go 端和 bessd 端。
- **抓包方案**（tcpdump lo:10514 + tshark 解 HTTP/2）：不改代码，但 HPACK 要从建连开始解，必须在 pfcpiface 连上 bessd 之前就开始抓，实际上要重启 pfcpiface，操作上更麻烦。
- **`stats.Handler` 的 `OutPayload`**：它是数据交给 grpc-go 内部发送队列的时刻，loopy writer 什么时候真正写 socket 不确定，不能当作到达 bessd 的时间。
- **开/关对比实验**。
