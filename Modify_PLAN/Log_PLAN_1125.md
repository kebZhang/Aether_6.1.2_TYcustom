# Aether 6.1.2 TYcustom：加 HTTP / DB / AMF / PFCP 日志的计划（2026-11-25，11-30 修订）

状态：2026-11-30 已按本计划改完代码（§10 的 P0–P4，以及 P5 的收集脚本 `cloudlab/K8s/Deploy_Aether/collect_HTTPDBAMFPFCPlog_Aether.sh`；P5 的 ACCESSLOG 文档没写）。本地用 go1.27.1 交叉编译通过（开关 true / false 两种都编过），还没有提交，也还没在集群上验证。

**11-30 修订了什么**
- 加了一个日志开关：每个 NF 一个编译期常量，只分"有日志 / 没日志"，不分日志类型（§2 R1）。build 脚本检查各 NF 的开关是否一致并打印出来，不改 tag（§7.1）。
- 改正 11-26 审阅发现的 4 处错误，这几处照原计划写会编译失败或者记错：AMF worker 和 UL 的打点位置（§5）、dbtrace 循环引用（§4.3）、NRF 的包装位置（§4.3）、PCF 中间件的位置（§3.4）。
- 补上原计划没写清、实施时会卡住的细节：conn_slot 怎么拿到（§3.3）、SMF rx 行什么时候写（§6.2）、UPF fp 打点放在哪里（§6.3），以及 R4/R8 漏列的项（§2）。
- 重传不专门处理（§6.1）。

参考实现是 `Free5gc-TYcustom` HEAD `1c6592f`，用到的部分如下：
- `NFs/<nf>/internal/accesslog`：HTTP_log、DB_log、AMF_log、AMF_worker_log
- `NFs/<nf>/internal/dbtrace`
- `NFs/amf/internal/msgtrace`
- `NFs/{smf,upf}/internal/pfcplog`
- `ACCESSLOG.md`、`cloudlab/K8s/collect_HTTPDBAMFPFCPlog_Free5gc_1122.sh`
- free5gc 的 `xnet/`（golang.org/x/net v0.47.0 的打点分叉）Aether **不用**，原因见 §0 第 1 条

下文的行号都以当前工作区为准，实施时要重新核对。

---

## 0. 结论

**目标**：在 Aether 的 NF 里写出 5 个文件：`HTTP_log.txt`、`DB_log.txt`、`AMF_log.txt`、`AMF_worker_log.txt`、`PFCP_log.txt`。DB_log、AMF_log、AMF_worker_log、PFCP_log 的文件名、字段名和 join 键都和 free5gc 一样。HTTP_log 保留 free5gc 的键名，但拿不到的字段留空，客户端行和服务端行的配对方式也不同（§3）。默认路径是 `/tmp/`，可以用同名环境变量覆盖。

下面这些 Aether 的情况和 free5gc 不同，决定了方案的形状：

1. **HTTP/2：不改、不换 Aether 现在用的 HTTP/2 代码（2026-11-25 决定）**
   - free5gc 的 HTTP/2 来自外部库 `golang.org/x/net/http2`，TYcustom 把它换成本地改过的副本，在 HTTP/2 内部打点。
   - Aether 的 HTTP/2 来自 Go 1.27.1 标准库（`net/http/internal/http2`），随 Go 工具链发布，go.mod 的 replace 管不到。
   - 所以 Aether 只在 HTTP 代码外面取时间：客户端用包在现有 Transport 外面的 RoundTripper 加上标准库自带的 httptrace 回调，服务端用 gin 中间件。
   - 代价：free5gc 每个 SBI 事务的 13 个时间点里，Aether 能拿到 7 个（其中 1 个是近似），另外拿不到 stream_id。详见 §3.1。
   - 曾考虑过、已放弃的做法：让 SBI 改用 x/net 里保留的旧版完整实现（`-tags http2legacy`）并移植 free5gc 的分叉；或者在编译时给 Go 自带的 HTTP/2 源码打补丁。
2. **SBI 走 TLS**：chart 里每个 NF 都是 `sbi.scheme: https`，服务端走 `ListenAndServeTLS`。free5gc 用的是 h2c。
3. **Aether 6.1.2 没有 CHF**：`NFs/` 下没有 chf 源码，SMF/PCF/AMF 里也没有 nchf 客户端，所以 CHF 的 HTTP log 不适用。
4. **UPF**
   - UPF 是 bess-upf：PFCP 由 Go 写的 `pfcpiface`（容器 `pfcp-agent`）处理，数据面是 C++ 的 `bessd`。
   - 当前部署是 `omec-user-plane.enable: false`，UPF 没有部署。PFCP_log 可以先编进镜像，但要等 UPF 启用后才会有数据。
5. **Mongo：当前部署下只有 UDR 和 NRF 访问 Mongo**
   - UDR 和 NRF 各有自己的 `DBInterface`。
   - AMF 和 SMF 的代码里有 Mongo 存储，但只有 `enableDBStore: true` 时才会连接（`amf/service/init.go` 的 `if self.EnableDbStore`、`smf/service/init.go:279`）。chart 默认和我们的 values 都是 false，所以这两个 NF 不访问 Mongo。
   - Aether 的 PCF 不访问 Mongo（free5gc 的 PCF 访问）。
   - UDR 在 Mongo 外面多了一层读缓存：`producer/db_cache.go`，覆盖 6 个集合，TTL 30 s。

---

## 1. 覆盖范围

| NF | HTTP 客户端 | HTTP 服务端 | DB_log | AMF_log / worker_log | PFCP_log |
|---|---|---|---|---|---|
| AMF | ✓ | ✓ | —（enableDBStore=false，不连 Mongo） | ✓ | — |
| AUSF | ✓ | ✓ | — | — | — |
| UDM | ✓ | ✓ | — | — | — |
| UDR | ✓ | ✓ | ✓（common 库 + auth 库） | — | — |
| PCF | ✓ | ✓ | —（Aether PCF 不访问 Mongo） | — | — |
| NRF | ✓ | ✓ | ✓ | — | — |
| SMF | ✓ | ✓ | —（同 AMF） | — | ✓ |
| NSSF | ✓ | ✓ | — | — | — |
| UPF | — | — | — | — | ✓（`pfcp-agent` 容器） |
| CHF | 不存在 | | | | |

NSSF：2026-11-25 确定加上（AMF 注册时会调 NSSF，free5gc 也打了它的日志）。

DB_log：2026-11-25 确定只给访问 Mongo 的 NF 加，也就是 UDR 和 NRF。以后如果打开 AMF/SMF 的 `enableDBStore`，再按 §4 末尾的方法给它们加。

---

## 2. 不增加额外时延的规则（所有日志共用）

**R1 日志开关（11-30 定）**

开关只分"有日志 / 没日志"，不按 HTTP_log、DB_log 等类型分开控制。

- **开关在哪里**：每个 NF 的 `NFs/<nf>/internal/accesslog/switch.go`，全文件只有这一个常量：

  ```go
  package accesslog

  // TYcustom 日志开关：true = 写 /tmp 下本 NF 的全部日志；false = 一行都不写。
  // 改完要重新 build_aether_images.sh、apply_aether_images.sh。
  // 8 个 NF 和 upf 的开关必须一致，build 脚本会检查（Update_Aether/build_aether_images.sh）。
  const Enabled = true
  ```

  - 8 个控制面 NF 和 UPF 各一份，路径相同。UPF 是 `NFs/upf/internal/accesslog/switch.go`，那个包里只有这一个常量，给 pfcplog 读。
  - 为什么是 9 份：每个 NF 是独立的 Go 模块，镜像也分开编译，没有一个地方能让 9 个 NF 共用。放进 shared-libs 就要给每个 NF 的 go.mod 加 replace。build 脚本要求 9 份一致，所以效果上就是一个总开关（§7.1）。
  - 一个 NF 里的所有日志代码（accesslog、dbtrace、msgtrace、pfcplog）都只读 `accesslog.Enabled`，不再各有各的开关。
- **设为 `false` 时**：
  - 不建 channel，不开文件，不起 writer goroutine；
  - 每个调用点先判断 `accesslog.Enabled`，连参数都不构造；
  - `accesslog.Wrap`、`dbtrace.Wrap` 直接返回传进来的原对象，没有包装层，HTTP 客户端也不挂 httptrace；
  - 因为是常量，关掉的分支会被编译器整段删除。和不加日志的代码相比，只多了几个不会被赋值的结构体字段（§5、§6）。
- **怎么切换**：开关是编译期常量，运行中不能切。改完 9 个文件后重新 build、apply。

**R2 热路径只做三件事**

1. `time.Now()`（vDSO，几十 ns）；
2. 在不是串行点的 goroutine 上，把一行拼成 JSON；
3. 用 `select`+`default` 非阻塞地放进 channel。队列满了就丢弃并计数，绝不阻塞。

**R3 单写者**

每个进程只有一个 writer goroutine 持有文件：bufio 缓冲 1 MiB，每 200 ms flush 一次，不做 fsync。因为只有一个写者，行与行不会交错。

**R4 串行点上只打时间戳，不拼 JSON**

串行点是指一个 goroutine 依次处理多条消息的地方。在这里拼一次 JSON，后面排队的每条消息都会被推迟。Aether 里的串行点有：
- HTTP/2 客户端连接的读循环：`GotFirstResponseByte` 回调在这个 goroutine 上执行，回调里只存一个 `time.Now()`；
- HTTP/2 客户端的发请求锁 `reqHeaderMu` 和连接写锁 `cc.wmu`：`WroteHeaders` 回调执行时同时持有这两把锁（`encodeAndWriteHeaders` 在 `transport.go:1376` 拿 `wmu`，`:1300` 才释放 `reqHeaderMu`），回调里同样只存一个 `time.Now()`；
- AMF 每个 SCTP 关联的读 goroutine：只取 `time.Now()`；
- SMF 的 PFCP 读 goroutine；
- UPF 每个 SMF 对端的读 goroutine：读包、处理、回包都在这一个 goroutine 里，所以只把定长的 `Record` 交给 writer，由 writer 拼 JSON，做法和 free5gc 的 pfcplog 一样（`Record` 里的地址和 ue_id 是 `net.Addr`、`string`，含指针，同 free5gc；复制它们不分配内存）。

**R5 GC**

channel 的元素里含指针时，每次 GC 都要扫描整个 channel 缓冲区。
- free5gc 的主队列是 `1<<21` 个 record，每个 16 B，共 32 MiB。
- Aether 建议主队列用 `1<<18`。按 RQ2000、UDR 每个 UE 约 20 行估算，约 4 万行/s，`1<<18` 够存 6 s 积压。跑完要检查 `Dropped() == 0`。
- pfcplog 队列用 `1<<13`，元素是 `Record` 值（含 `net.Addr`、`string` 字段，同 free5gc）。队列小，GC 扫描量也小。

**R6 行缓冲复用**

行缓冲用 `sync.Pool` 复用。初始容量沿用 free5gc 实测的行长：client 行 768 B，server 行 512 B，DB 行 320 B，NGAP 行 160 B，worker 行 384+160×SBI 次数。

**R7 不用重型格式化**

不经过 zap、fmt 或 encoding/json。唯一的例外是 2 个端点的 body 嗅探，见 §3.3。

**R8 仍在请求路径上的开销**

下面几项本计划先接受，其中前 4 项和 free5gc 相同；要再往下降，见 §9。
- 客户端：`LogHTTP` 在 `RoundTrip` 返回给调用者之前同步拼 JSON，约 1 µs。
- 服务端：`InboundLogger` 在 `c.Next()` 之后拼 JSON。这时 handler 已经写完响应，但响应要等中间件链返回后才 flush，所以响应会晚约 1 µs 发出。
- 所有生产者共用一个 channel 锁。free5gc 1020 实测：RQ1600、128 个 P 时，这把锁对每个 UE 的直接影响 ≤ 2.5 ms。
- 2 个端点的 body 嗅探：`json.Unmarshal` 到一个 map。
- DB（11-30 补列）：每次 Mongo 操作返回后，在 UDR/NRF 的 handler goroutine 上拼一行，约 1 µs。handler 里访问几次 Mongo，就多几次。
- AMF（11-30 补列）：UL 行、DL 行和 worker 行都在 UE 的 worker goroutine 上拼。另外每条 NGAP 消息多一次 `context.WithValue` 分配。
- SMF（11-30 补列）：`pfcp_result_consumed` 事件在 SM 上下文 goroutine 上产生。这个 goroutine 拿到 PFCP 结果后马上要继续 PDU 流程，所以这一项在关键路径上。实现时只在这里取两次时间、放一个 `Record` 进 pfcplog 的队列，JSON 由 writer 拼。

**R9 对照组**

基线镜像用同一份代码，只把开关设为 `false`，和开日志的镜像对比。两组镜像用不同的 tag（自己起名区分，§7.1）。HTTP/2 代码没有换，所以两者的差别只有日志本身。

---

## 3. HTTP_log（不改 Aether 的 HTTP/2 代码）

前提：Aether 继续用 Go 1.27.1 标准库自带的 HTTP/2，不换实现，也不改 Go 源码。所有时间都在 HTTP 代码外面取：

- **客户端**：一个包在现有 Transport 外面的 RoundTripper，加上标准库 `net/http/httptrace` 的回调。Go 1.27.1 内部的 HTTP/2 仍然会调用这些回调，2026-11-25 已对照 `go1.27.1` 的 `src/net/http/internal/http2/transport.go` 核实：
  - `GotConn`：`:424`，在 `RoundTripOpt` 的重试循环里，每次尝试调一次；
  - `WroteHeaders`：`:1409`，请求头帧已写进 socket，随后 `:1300` 释放 `reqHeaderMu`；
  - `WroteRequest`：`:1326-1341`，请求体也写完了；
  - `GotFirstResponseByte`：`:2128`，客户端读循环收齐了响应的 HEADERS。
- **服务端**：gin 中间件。标准库的 HTTP/2 服务端不提供任何逐请求的回调。

### 3.1 能拿到哪些字段

free5gc 每个 SBI 事务有 13 个时间点：客户端 7 个 + recvwholeresp + 服务端 4 个 + W。Aether 能拿到其中 7 个，`wrote_headers` 算近似。

**Aether 的 7 个记录点（按时间顺序，以 UDM 发请求给 UDR 为例）**

| # | 哪一侧 | 字段 | 记录的时刻 | 怎么拿到 |
|---|---|---|---|---|
| 1 | UDM（客户端） | `req_time` | openapi 已经把 body 序列化好、建好请求，把请求交给 HTTP 库（调用 RoundTrip）之前 | 包在 Transport 外面的那一层 |
| 2 | UDM | `wrote_headers` | 请求头帧写进 socket。在此之前，库内部已经完成：拿到连接、在发送锁 `reqHeaderMu` 上排队、HPACK 编码、TLS 加密。此刻还没释放发送锁，也还持有连接写锁 `cc.wmu`（`:1376`） | httptrace `WroteHeaders`（`transport.go:1409`，随后 `:1300` 释放锁） |
| 3 | UDM | `wrote_time` | 请求体也写进 socket；没有 body 的请求和第 2 点几乎同时 | httptrace `WroteRequest`（`transport.go:1326-1341`） |
| 4 | UDR（服务端） | `req_time` | handler goroutine **已经被调度上 CPU、开始执行**，进入 gin 中间件。注意：这不是 handler goroutine 被创建的时刻（free5gc 的 G 点），两者之间那段调度等待在这里看不到 | gin 中间件，`c.Next()` 之前 |
| 5 | UDR | `resp_time` | handler 结束。响应在 handler 执行时已经写进 HTTP 库的缓冲，要等 handler 返回后，库才真正把它发出 | gin 中间件，`c.Next()` 之后 |
| 6 | UDM | `got_first_byte` | 客户端读循环收到并解码完响应的 HEADERS（在库内部、在读循环 goroutine 上） | httptrace `GotFirstResponseByte`（`transport.go:2128`） |
| 7 | UDM | `resp_time` | 库把响应交还给调用方（RoundTrip 返回），调用方 goroutine 继续往下执行。比第 6 点晚：中间隔着读循环把响应交给调用方、调用方被调度 | 包在 Transport 外面的那一层 |

上表的行号都指 go1.27.1 的 `src/net/http/internal/http2/transport.go`。

按这 7 个点可以切出 6 段：

| 段 | 包含什么 |
|---|---|
| 1→2 | 客户端拿连接、在发送锁上排队、编码和加密请求头、写 socket。拆不开 |
| 2→3 | 写请求体 |
| 3→4 | 网络、UDR 的 readFrames/serve 收帧和派发、handler goroutine 被调度、gin 路由。拆不开（free5gc 用 recvwholereq、G 拆） |
| 4→5 | UDR handler 自身，包括它访问 Mongo（Mongo 那部分可以用 DB_log 单独看） |
| 5→6 | UDR 把响应写出 socket（加密在这里）、网络、UDM 读循环收帧和解密。拆不开（free5gc 用 W 拆） |
| 6→7 | UDM 读循环把响应交给调用方，调用方 goroutine 被调度 |

**客户端行**

| 字段 | Aether 的来源 | 和 free5gc 比 |
|---|---|---|
| `src dst method uri ue_id` | 包装层 | 相同 |
| `conn`、`conn_reused` | `GotConn` 回调（本地 addr:port、是否复用连接） | 相同 |
| `conn_slot` | `multiconn_transport.go` 轮到的槽位号 | 相同 |
| `retry_count` | `GotConn` 被调用的次数 − 1 | 含义相同，来源不同 |
| `req_time` | 包装层调用 RoundTrip 之前 | 相同 |
| `wrote_headers`（新键） | `WroteHeaders` 回调 | ≈ free5gc 的 `req_header_mu_rel_time`：同样在释放发请求锁的位置，只差这把锁的一次 channel 接收 |
| `wrote_time` | `WroteRequest` 回调 | 相同 |
| `got_first_byte` | `GotFirstResponseByte` 回调 | 相同 |
| `resp_time` | RoundTrip 返回 | 相同 |
| `stream_id` | **拿不到**，写 0 | |
| `req_header_mu_start_time`（M）、`req_header_mu_acq_time`（M2）、`req_header_mu_rel_time`（M3） | **拿不到**，写空串 | M3 用上面的 `wrote_headers` 代替 |
| `recvwholeresp` 事件行 | **拿不到** | |

**服务端行**

| 字段 | Aether 的来源 | 和 free5gc 比 |
|---|---|---|
| `dst method uri ue_id conn req_time resp_time latency_us req_had_body` | gin 中间件（`conn` = `Request.RemoteAddr`） | 相同 |
| `src` | `"NaN"` | 相同 |
| `server_request_id` | 不需要了。它在 free5gc 里只用来 join W 事件 | |
| `stream_id`、`server_handler_go_time`（G）、`recvwholereq` | **拿不到** | |
| `server_response_headers_flushed` 事件行（W） | **拿不到** | |

**拿不到的点意味着什么**

时间线上有两段只能看成一整段，拆不开：

1. **请求段**：从客户端 `wrote_time` 到服务端 `req_time`。
   - 包括：网络传输、服务端读帧和派发、handler goroutine 等调度、gin 中间件。
   - free5gc 能用 recvwholereq 和 G 把这段拆开。
2. **响应段**：从服务端 `resp_time` 到客户端 `got_first_byte`。
   - 包括：服务端把响应写出 socket、网络传输、客户端读循环。
   - free5gc 能用 W 把这段拆开。

此外：
- 客户端在发请求锁 `reqHeaderMu` 上排队等了多久（free5gc 的 M→M2）看不到。只能看到 `req_time → wrote_headers` 这一整段：排队、持锁、加密、写 socket 都在里面。
- Aether 的 SBI 走 TLS，加密和解密分别落在上面的请求段和响应段里。

### 3.2 客户端和服务端的行怎么配对

free5gc 用 (conn, stream_id) 配对。Aether 拿不到 stream_id，有两种办法：

- **A（推荐）：加一个请求头**
  - 客户端包装层给每个 SBI 请求加一个头 `X-Ty-Req-Id: <srcNF>-<进程启动时间>-<序号>`，客户端行写下这个值；
  - 服务端中间件读出这个头，写进服务端行，还可以把 `src` 填成发送方 NF，不再是 `"NaN"`；
  - 这样每对行都能精确配对，不管同一条连接上同时有多少个相同 URI 的请求；
  - 成本：每个请求多约 40 字节的 HPACK 头（值每次都不同，不能被压缩表复用），外加客户端复制一次 header map（RoundTripper 不应修改调用者的请求）；
  - 只改了请求里的一个头，HTTP/2 代码不动。
- **B：不加头**
  - 用 (conn, method, uri) 加上时间先后配对：客户端 `wrote_time` ≤ 服务端 `req_time` ≤ 服务端 `resp_time` ≤ 客户端 `got_first_byte`；
  - 同一条连接上同时有相同 URI 的请求时，会配错或者配不上。高负载下这种情况更多。

### 3.3 客户端改法

**现在的情况**

- `amf ausf udm udr pcf nrf` 各有一个 `multiconn_transport.go`。它在 `init()` 里把 `http.DefaultTransport` 换成 8 个标准库 `http.Transport` 克隆，按对端轮询。
- 所有 openapi 客户端都是 `cfg.HTTPClient = &http.Client{}`，Transport 为 nil。几个回调客户端的 Transport 也是 nil：
  - `amf/producer/callback/http.go:20`
  - `udm/producer/callback/callback.go:22`
  - `pcf/internal/notifyevent/send_smpolicy_update.go:26`
  - `pcf/producer/policyauthorization.go:34`
  - `amf/consumer/communication.go:175` 用的 `http.DefaultClient`

  所以只要替换 DefaultTransport 这一处，就覆盖了全部客户端。不需要像 free5gc 那样改每个 `NewConfiguration` 调用点。

**改法**

- `multiconn_transport.go` 的 `init()` 改成 `http.DefaultTransport = accesslog.Wrap(newMultiConnTransport(sbiConnsPerPeer))`。
  - 里面的 8 个标准库 Transport、轮询方式和各项参数都不变。
  - 包装层只对 SBI 请求打日志，判断依据是 URI 第一段形如 `nXXX-`。其他请求原样放过，例如 `http://webui:5001` 的配置轮询。
- `Enabled` 时，每个 SBI 请求做这些事：
  1. 挂上 `httptrace.ClientTrace`，回调里只存时间或计数；
  2. 记 `req_time`；
  3. （办法 A）加请求头；
  4. 调用原来的 RoundTrip；
  5. 记 `resp_time`，拼一行，放进队列。
- `wrote_time` 有可能在 RoundTrip 返回之后才被写入：响应先到、请求体还没写完的罕见情况。所以回调和读取都用 atomic；读到 0 就写空串。free5gc 每个文件里也有 ≤2 条这种空值。
- 每个请求的 trace 和记录结构都新分配，不放进 sync.Pool。原因同上：`WroteRequest` 可能在 RoundTrip 返回后才回调，复用会把这个时间写到别的请求上。
- **conn_slot 怎么拿到（11-30 补）**
  - 槽位号是 `multiConnTransport.RoundTrip`（`multiconn_transport.go:47`）里算出来的，包在外面的包装层看不到。
  - 做法：包装层在请求的 ctx 里放一个 `*int32`（`accesslog.WithSlot`）。`multiConnTransport.RoundTrip` 算出槽位后，如果 ctx 里有这个指针，就把槽位号写进去。`multiconn_transport.go` 只加这 2 行。
  - RoundTrip 是同步调用，包装层在它返回后再读，不用加锁。开关关闭时 ctx 里没有这个指针，这 2 行什么都不做。
- **smf、nssf**：现在没有 `multiconn_transport.go`，用的是标准库默认 Transport，相当于 1 个槽位。新增同一个文件，`sbiConnsPerPeer = 1`，保持现在的连接数。
- **dst NF**：从 URI 的第一段 `nXXX-` 推出来，同 free5gc 的 `nfFromServicePrefix`。
- **ue_id**：同 free5gc，只嗅探两个端点的 body：
  - `POST .../nausf-auth/v1/ue-authentications`：取 `supiOrSuci`
  - `POST .../npcf-am-policy-control/v1/policies`：取 `supi`
  - body 从 `req.GetBody()` 拿一份副本来读，不读 `req.Body` 本身，否则真正发出去的请求就没有 body 了。openapi 的请求 body 是 `*bytes.Buffer`，`http.NewRequest` 会自动设好 GetBody。GetBody 为 nil 时不嗅探，ue_id 留空。

### 3.4 服务端改法

- 加 `InboundLogger` 中间件：在每个 NF 的 `router := utilLogger.NewGinWithZap(logger.GinLog)` 下一行写 `router.Use(accesslog.InboundLogger())`，**必须在这个 NF 的任何 `AddService` 之前**（11-30 改）。
  - 原因：gin 的 `Use` 只对之后注册的路由生效。`AddService` 里调 `router.Group` 注册路由时，中间件链就已经定下来了。
  - `NewGinWithZap` 所在的行：`amf/service/init.go:133`、`ausf:101`、`udm:113`、`udr:114`、`pcf:108`、`nrf:98`、`smf:267`、`nssf:99`。
  - **PCF**：现有的 `router.Use(cors...)` 在 `pcf/service/init.go:121`，排在 `AddService`（:110-117）之后，所以这个 cors 实际不生效。`InboundLogger` 要插在 :109，不能挨着 :121 的 cors 放，否则 PCF 一行都记不到。
  - **AMF**：cors 在 :134，在 `AddService`（:146 起）之前，`InboundLogger` 放在 :134 前面即可。
  - `NewGinWithZap` 自己已经装了 `ginToZap`、`ginRecover` 两个中间件（`shared-libs/util@v1.8.10/logger/logger.go:71`），所以 `InboundLogger` 实际排第 3。`ginToZap` 在内层 handler 返回后打一条 Info 日志，这一步落在我们的 `resp_time` 之后、响应发出之前。我们的 values 把各 NF 的日志级别设为 error，这条日志不会输出。
- 中间件做这些事：
  1. 在 `c.Next()` 前记 `req_time`；
  2. 用 `defer` 记 `resp_time` 并写行。handler panic 时由外层的 `ginRecover` 接住，写在 `c.Next()` 后面的普通代码不会执行，用 defer 才不会丢行；
  3. `conn` 取 `Request.RemoteAddr`，和客户端的 `conn` 是同一个字符串；
  4. （办法 A）读请求头 `X-Ty-Req-Id`。
- `http2_util.NewServer`、`ListenAndServeTLS` 都不动。

### 3.5 可选：不改 HTTP 代码也能补的两样

1. **连接开、关事件**
   - 做法：在 `service/init.go` 里给 `http.Server` 设一个 `ConnState` 回调（这是 http.Server 的配置项，不是 HTTP/2 代码），只记 `StateNew` 和 `StateClosed` 两种状态，写一行 `{"event":"conn","state":...,"conn":RemoteAddr,"time":...}`。
   - 成本：每条连接一次，不是每个请求一次。
   - 用处：看连接什么时候被新建、被关掉。free5gc 0914 的审计发现，一条连接上的并发流达到 250 时客户端会再开一条连接。
2. **body 读完的时刻（近似）**
   - 做法：客户端把 `resp.Body` 包一层，服务端把 `Request.Body` 包一层，在读到 EOF 时打点，写成单独的事件行，用 req_id 和主行配对。
   - 局限：这记的是调用方读完 body 的时刻，等于"数据到齐"和"调用方去读"两者中较晚的那个，不是 free5gc 的 recvwholeresp / recvwholereq（读循环收到最后一帧的时刻）。
   - 用处：SBI 的 body 通常只有一帧，用处有限。

### 3.6 Flush

各 NF 收到 SIGTERM 的处理函数里，在 `os.Exit` 之前调用 `accesslog.Flush()`。例如 AMF 在 `amf/service/init.go` 约 270 行的 signal goroutine。

---

## 4. DB_log

**决定（2026-11-26）**：给所有访问 Mongo 的 NF 加 DB_log，字段和 free5gc 完全一样。

### 4.1 哪些 NF 访问 Mongo（2026-11-26 逐个核对）

| NF | 访问 Mongo？ | 依据 | 本计划 |
|---|---|---|---|
| UDR | 是：common 库 + auth 库 | `producer/db_adapter.go`，注册路径上的订阅数据读写都在这里 | 加 |
| NRF | 是 | `dbadapter/dbadapter.go`，NF 注册、发现、心跳 | 加 |
| AMF | 现在否 | 代码里有 Mongo 存储，但只在 `enableDBStore: true` 时才连接（`amf/service/init.go` 的 `if self.EnableDbStore`）；chart 默认和我们的 values 都是 false | 现在不加，见 4.4 |
| SMF | 现在否 | 同 AMF（`smf/service/init.go:279`） | 现在不加，见 4.4 |
| AUSF、UDM、PCF、NSSF | 否 | go.mod 里有 mongo-driver（经 util 间接引入），但没有一个代码文件用到 | — |
| UPF | 否 | go.mod 里没有 mongo-driver | — |

webui 也访问 Mongo，但它不在我们的 NF 范围内，也不由 `build_aether_images.sh` 编译，不加。

### 4.2 行格式（和 free5gc 完全一样）

每次 Mongo 操作一行，JSON Lines，写到 `/tmp/DB_log.txt`：

| 字段 | 内容 |
|---|---|
| `nf` | 发起操作的 NF：`UDR` / `NRF` |
| `mongo` | 固定写 `"mongodb"`，同 free5gc。UDR 的 auth 库只放 `subscriptionData.authenticationData.authenticationSubscription` 这一个集合，用 `resource` 就能区分两个库 |
| `resource` | 集合名 |
| `operation` | 被包装的方法名去掉 `RestfulAPI` 前缀，同 free5gc 的命名方式：`GetOne`、`GetMany`、`PutOne`、`PutOneTimeout`、`PutOneNotUpdate`、`PutMany`、`DeleteOne`、`DeleteMany`、`MergePatch`、`JSONPatch`、`JSONPatchExtend`、`Post`、`PostMany`；NRF 还有 `ReplaceIfUnchanged` |
| `ue_id` | 从过滤条件里按 free5gc 的 `ueIDKeys` 顺序取（Aether 用的键是 `ueId`）；没有就留空，例如 NRF 用 `nfInstanceId` 过滤 |
| `req_time` | 调用 Mongo 之前（RFC3339Nano，UTC） |
| `resp_time` | Mongo 调用返回之后 |
| `latency_us` | `resp_time − req_time`，微秒 |

示例：

```json
{"nf":"UDR","mongo":"mongodb","resource":"subscriptionData.authenticationData.authenticationSubscription","operation":"GetOne","ue_id":"imsi-208930000000001","req_time":"2026-11-26T09:00:00.123456Z","resp_time":"2026-11-26T09:00:00.124000Z","latency_us":544}
```

### 4.3 做法

写一个装饰器 `internal/dbtrace.Wrap(inner)`。每个方法：
1. 取 `req_time`；
2. 调用 inner；
3. 取 `resp_time`；
4. 拼一行放进 accesslog 的队列，只放队列，不碰文件。

free5gc 是逐个调用点把 `mongoapi.X` 换成 `dbtrace.X`。Aether 的 UDR 和 NRF 都通过一个 `DBInterface` 变量访问 Mongo，所以只需在建 client 的地方包一次。

**接口类型声明在 dbtrace 自己里面（11-30 改，避免循环引用）**

- UDR 的 `DBInterface` 定义在 `producer` 包（`producer/db_adapter.go:19`），NRF 的定义在 `dbadapter` 包（`dbadapter/dbadapter.go:58`）。这两个包都要 import dbtrace 来调 `Wrap`，所以 dbtrace 不能反过来 import 它们去引用 `DBInterface`，否则编译报 import cycle。
- 做法：dbtrace 里声明一个接口 `dbtrace.DB`，方法和本 NF 的 `DBInterface` 完全相同，签名是 `Wrap(inner DB) DB`。Go 的接口按方法集匹配，所以：
  - `*mongoapi.MongoClient`（UDR）、`*dbadapter.MongoDBClient`（NRF）可以直接传给 `Wrap`；
  - `Wrap` 的返回值可以直接赋给 `producer.DBInterface` / `dbadapter.DBInterface`。
- UDR 的 `dbtrace.DB` 有 14 个方法（含 `EnsureIndex`）；NRF 的有 12 个（含 `RestfulAPIReplaceIfUnchanged`，没有 `EnsureIndex`）。两个 NF 的 dbtrace 各写各的。
- 以后如果 Aether 的 `DBInterface` 加了方法而 dbtrace 没跟着加，赋值的地方会编译报错，不会悄悄漏记。

| NF | 包在哪里 | 说明 |
|---|---|---|
| UDR | `producer/db_adapter.go` 的 `setCommonDBClient`（:45）/ `setAuthDBClient`（:54） | 写成 `newCachedDBClient(dbtrace.Wrap(mClient))`，**包在缓存里面**。这样只记真正到了 Mongo 的操作，`db_cache.go` 的缓存命中（6 个集合，TTL 30 s）不记 |
| NRF | `dbadapter/dbadapter.go:234` 的 `DBClient = wrapped`，改成 `DBClient = dbtrace.Wrap(wrapped)`（11-30 改） | **不能包 `ConnectToDBClient` 的返回值**：调用方 `nrf/service/init.go:96` 把返回值丢掉了，NRF 运行时一直用全局变量 `DBClient`。后面建索引（:250 起）继续用没包装的 `wrapped`，不受影响。`RestfulAPIReplaceIfUnchanged`（:196）是接口方法，一样被包到。`mongoDBStreamEnable: false`，变更流（:238-241）不会启动 |

**不记的方法**：UDR 的 `EnsureIndex` 只在启动时调用，直接转给 inner，不写行。NRF 建索引用的是 `wrapped`，本来就不经过包装层。

**开关**：只看 `accesslog.Enabled`（R1）。关掉时 `Wrap` 直接返回 inner，没有包装层。

### 4.4 以后打开 AMF/SMF 的 enableDBStore 时

包装的位置是全局变量 `mongoapi.CommonDBClient`，字段和做法同上。必须等 `amf/context/db.go:186` 的 `.(*mongoapi.MongoClient)` 类型断言之后再替换，否则断言会失败。

---

## 5. AMF_log 和 AMF_worker_log

**行格式**

和 free5gc 一样：
- AMF_log：`nf dir nas_type ue_id sctp_time`
- AMF_worker_log：`nf ue_id nas_type t_start t_end sbi[{call,before,after}]`

**Aether 的调用路径**（和 free5gc 不同）

1. `ngap/service/service.go:382` 调 `conn.SCTPRead`。每个 SCTP 关联有一个读 goroutine。
2. 读到数据后调 `HandleMessage` → `ngap.Dispatch`（`ngap/dispatcher.go:136`）。Dispatch 还在这个读 goroutine 里，在这里完成 NGAP 解码。
3. 分两种情况：
   - 已经有 AmfUe：把消息 `SubmitMessage` 到这个 UE 的 EventChannel goroutine，由 `NgapMsgHandler`（:203）处理，ctx 是 `Background`；
   - 还没有 AmfUe：`go DispatchNgapMsg`。
4. 然后进入 `HandleInitialUEMessage` / `HandleUplinkNasTransport(ctx, ...)` → `nas.HandleNAS(ctx, ...)`（`nas/handler.go:20`）。
5. **HandleNAS 里还要再分两种情况（11-30 补）**：
   - **RanUe 还没关联 AmfUe**（`nas/handler.go:37-95`）。新 UE 的 RegistrationRequest 都走这条。这时 HandleNAS **不解码**：它新建 AmfUe 和 AmfUe 的 EventChannel，把 NAS 原始字节连同 ctx 包成 `NasMsg`（`Context: ctx`，:88），投进 EventChannel（:93）就返回。解码和后面的处理（包括调 AUSF）在 EventChannel goroutine 上的 `DispatchMsg`（:111）里进行。
   - **已有 AmfUe**。AuthenticationResponse、SecurityModeComplete 走这条：HandleNAS 直接解码（:101），然后调 `nas.Dispatch`（:106）。
   - 两条路径最后都调 `nas.Dispatch(ctx, amfUe, anType, procedureCode, msg)`（`nas/dispatch.go:25`）。到这里消息已经解码，ctx 也一路带过来了：第一条路径的 ctx 是经 `NasMsg.Context` 带到 `DispatchMsg`（:119）的。

**改动**

1. **recvTime**：在 `ngap.Dispatch` 入口取 `time.Now()`，只在 `Enabled` 时取。Dispatch 和 `SCTPRead` 在同一个读 goroutine 上，紧接着 `SCTPRead` 返回后执行，所以不用改 service.go 的回调签名。按 R4，读 goroutine 上只取这一次时间。
2. **把 recvTime 传到 `nas.Dispatch`**：
   - `context.NgapMsg`（`context/amf_ue.go:445`）加一个字段 `RecvTime time.Time`；
   - `NgapMsgHandler` 和 `go DispatchNgapMsg` 两条路径都把 recvTime 放进 ctx（`accesslog.WithRecvTime`）；
   - `nas.Dispatch` 从 ctx 里取。第一条路径靠现有的 `NasMsg.Context` 传 ctx，不用另加字段。

   free5gc 用的是显式参数。这里用 ctx，是因为 ctx 已经一路传到了 `nas.Dispatch`，改动最少。代价是 `Enabled` 时每条消息多一次 `context.WithValue` 分配。
3. **上行（UL）**：在 `nas.Dispatch` 入口（消息已解码），对 `RegistrationRequest` / `AuthenticationResponse` / `SecurityModeComplete` 三种消息调 `LogNGAP("UL", ...)`。ue_id 取 Supi，没有就取 Suci；`RegistrationRequest` 的 SUCI 从消息体里解出来，同 free5gc 的 `suciFromRegistrationRequest`。
   - 11-30 改：原计划写的是"HandleNAS 解码后"。可是在第一条路径上 HandleNAS 根本不解码，RegistrationRequest 的 UL 行会记不到。
4. **worker 日志**：
   - `msgtrace` 包原样搬到 `amf/internal/msgtrace`。msgtrace 不能 import `amf/context`，因为 `amf/context` 要 import 它；
   - AmfUe 加一个字段 `WorkerTrace *msgtrace.Trace`，标签写 `json:"-" bson:"-"`：`enableDBStore=true` 时 AmfUe 会被序列化存进 Mongo（`context/db.go:411`），不加标签会把它也存进去；
   - 在 `nas.Dispatch` 入口记 T2，在 defer 里记 T8 并写 `LogWorker`；
     - 11-30 改：原计划放在 HandleNAS 的入口和 defer。可是在第一条路径上 HandleNAS 投递完就返回，T8 会在调 AUSF 之前就记下，`AUSF_ue-authentications` 落在窗口外面；
     - 含义：T2 是 worker goroutine 开始处理这条已解码消息的时刻。recvTime → T2 这一段包括 NGAP 派发、在 EventChannel 里排队、NAS 解码。
   - 10 个 consumer 函数的入口加 `defer ue.WorkerTrace.Track(name)()`，名字沿用 free5gc：

| call 名 | Aether 函数 |
|---|---|
| AUSF_ue-authentications | `consumer/ue_authentication.go` `SendUEAuthenticationAuthenticateRequest` |
| AUSF_5g-aka-confirmation | `SendAuth5gAkaConfirmRequest` |
| NSSF_ns-selection-registration | `consumer/nsselection.go` `NSSelectionGetForRegistration` |
| PCF_am-policy-create | `consumer/am_policy.go` `AMPolicyControlCreate` |
| UDM_sdm-am-data | `consumer/subscriber_data_management.go` `SDMGetAmData` |
| UDM_sdm-smf-select | `SDMGetSmfSelectData` |
| UDM_sdm-ue-context-in-smf | `SDMGetUeContextInSmfData` |
| UDM_sdm-subscribe | `SDMSubscribe` |
| UDM_sdm-nssai | `SDMGetSliceSelectionSubscriptionData` |
| UDM_uecm-registration | `consumer/ue_context_management.go` `UeCmRegistration` |

5. **下行（DL）**：
   - `gmm/message/send.go` 的 `SendAuthenticationRequest`（:94）、`SendSecurityModeCommand`（:270）、`SendRegistrationAccept`（:417）在调用 ngap 发送之前，先 `SetDLNas(type, ueID)`；
   - `ngap/message/send.go` 的 `SendToRanUe`（:85）在 `SendToRan` 写成功后调 `LogNGAP("DL", ...)`；
   - `SendToRan`（:20）现在没有返回值，改成返回 bool 表示写是否成功。现有调用都是语句调用（包括测试），不受影响。函数里有 `defer recover`，返回值要写成命名返回值 `ok bool`，panic 时返回 false。

   DL 打点在写完 socket 之后，不在发送路径上。

---

## 6. PFCP_log

**决定（2026-11-26）**：给 SMF 和 UPF 加 PFCP_log，记录下面列出的全部内容，包括 SMF 的"结果被取走"事件行和 UPF 的 `fp_start` / `fp_done`。

**数据什么时候有**：现在 UPF 没有部署（`omec-user-plane.enable: false`），也就没有 PDU 会话和 PFCP 交互，PFCP_log 编进镜像后是空的。等 UPF 部署后才有数据，也才能验证。

### 6.1 行格式

每次 PFCP 请求/响应交互一行，JSON Lines，写到 `/tmp/PFCP_log.txt`。字段同 free5gc 的 pfcplog，另加两处 Aether 专用字段。

**所有行都有的字段**

| 字段 | 内容 |
|---|---|
| `nf` | `SMF` / `UPF` |
| `role` | `tx` = 本 NF 发出请求并等响应；`rx` = 本 NF 收到请求并回响应 |
| `msg`、`msg_type` | 请求的消息名和类型号（29.244 表 7.3-1） |
| `seq` | PFCP 序号：发请求的一侧选定，响应里原样带回 |
| `seid` | 请求头里的 SEID（没有就是 0） |
| `local`、`peer` | 本端、对端地址，只用来核对，不用来 join |
| `ue_id` | SMF 填 SUPI；UPF 留空 |
| `rsp_msg_type` | 响应的类型号，没有响应就是 0 |
| `outcome` | `ok` / `timeout`（重传完仍没响应）/ `error` / `no_rsp` |

**tx 行的时间字段**：`send_start`、`req_written`、`rsp_recv`、`done`、`attempts`。

**rx 行的时间字段**：`req_recv`、`req_deq`、`rsp_start`、`rsp_written`、`done`。

**Aether 专用字段**

- SMF 的 tx 行加 `lseid`：SMF 自己的本地 SEID，取自 `PfcpEventData.LSEID`。用来和 6.2 的事件行 join。
- UPF 的 rx 行在行尾加 `fp_start`、`fp_done`，见 6.3。

时间统一写 RFC3339Nano UTC，没到达的写空串。

**join 键**

- SMF 的 tx 行 ↔ UPF 的 rx 行：方向 + `seq`。
- UPF 的 tx 行 ↔ SMF 的 rx 行：方向 + `seq`。
- `msg_type`、`seid` 只用来交叉核对。

两个方向的序号各自独立编号、会重叠，所以方向是 key 的一部分。SMF 的序号只在一个 SMF 进程内唯一，SMF 重启后从头开始，而 UPF 的日志是追加写的，所以每轮实验前要把两边的 PFCP_log 都清空，同 free5gc。

**重传（11-30 定）**：不专门处理。不为重传写额外的行，也不审计重传。`attempts`、`outcome` 只按上面的字段定义照常填写。

### 6.2 SMF（`smf/pfcp/udp`、`smf/fsm`、`smf/producer`）

**tx 行**：SMF 发给 UPF 的请求，包括 Association Setup、Heartbeat、Session Establishment / Modification / Deletion。

| 字段 | 取点 |
|---|---|
| `send_start` | `SendPfcp` 入口（`udp.go:149`），在发起请求的 goroutine 上 |
| `req_written` | `Transaction.Start` 里第一次 `WriteToUDP` 返回（`transaction.go` 约 142 行），在 `go startTxLifeCycle` 起的 tx goroutine 上 |
| `rsp_recv` | `readPfcpMessage` 里 `ReadFromUDP` 返回（`udp.go:185`）。先存在局部变量里，找到 tx 后用 atomic 写进 tx 的字段，再执行 `tx.EventChannel <- ReceiveValidResponse`。这个 channel 操作保证 tx goroutine 读到的值是写好的 |
| `done` | `Transaction.Start` 返回，也就是 tx goroutine 收到了"有效响应"的通知 |
| `attempts` | Start 循环里写了几次（1 = 没有重传） |
| `ue_id` | 用 `lseid` 查 SMContext 得到 SUPI。在 tx goroutine 结束时查，不在请求路径上 |

这一行在 `startTxLifeCycle` 结束时写（`udp.go:276`）。

**"PFCP 结果被取走"事件行**

在 Aether 里，真正等 PFCP 结果的是 SM 上下文的 goroutine，它阻塞在 `<-SBIPFCPCommunicationChan` 上。响应要先经过 `go Dispatch` → PFCP handler 处理，handler 才把结果送进这个 channel。所以从 `done` 到 SM 上下文继续往下走，还有一段时间不在 tx 行里。这一行就用来补上这段。

- 位置：所有阻塞等这个 channel 的地方。实现上新加了 `SMContext.WaitPFCPResult()`（`context/pfcp_result_log.go`），它在接收前后各取一次时间；下面 5 处把 `<-smContext.SBIPFCPCommunicationChan` 换成了它：
  - `fsm/handler.go:107`（会话建立）
  - `producer/pdu_session.go:683、980`
  - `producer/sm_pfcp_handling.go:24、47`
- 原计划列的另外两处没改（11-30 核对）：
  - `producer/pdu_session.go:617` 在 `/* */` 注释掉的代码里；
  - `producer/restoration.go:443` 是非阻塞地清掉残留值（`select` + `default`），不是在等结果。
- 字段：

| 字段 | 内容 |
|---|---|
| `nf` | `"SMF"` |
| `event` | `"pfcp_result_consumed"` |
| `lseid` | SM 上下文自己的本地 SEID（`PFCPContext[...].LocalSEID`） |
| `ue_id` | SUPI |
| `wait_start` | 开始等的时刻 |
| `consumed` | 从 channel 取到结果的时刻 |
| `result` | 取到的状态，例如 `SessionEstablishSuccess` |

- join：按 `lseid` + 时间先后，接到同一会话最近的那条 tx 行上。一个 SM 上下文同一时刻只等一个 PFCP 结果。

**rx 行**：UPF 发给 SMF 的请求，包括 Session Report、Heartbeat 等。

| 字段 | 取点 |
|---|---|
| `req_recv` | `ReadFromUDP` 返回 |
| `req_deq` | `go Dispatch(&msg)`（`udp.go:126`）起的 goroutine 开始执行 |
| `rsp_start` | 发响应时的 `SendPfcp` 入口 |
| `rsp_written` | 响应 tx 第一次 `WriteToUDP` 返回 |
| `done` | 留空。SMF 的响应发出后，不再有"处理结束"这个点 |

请求和它的响应之间，按 (peer, seq) 存一个 sync.Map 来传递时间戳，做法同 free5gc SMF。重传的请求会被 `findTransaction` 识别出来、不进 Dispatch，这种情况不写行。

**rx 行什么时候写（11-30 补）**：响应第一次 `WriteToUDP` 返回后，就在响应 tx 的 goroutine 上马上写，不等 `startTxLifeCycle` 结束。
- 原因：SMF 发出响应后，响应事务的 `Start()` 还要等 15 s 计时器到期才返回（`transaction.go:162-183`）。如果在事务结束时写，这一行要晚 15 s 才出现，跑完马上收集会漏掉。
- tx 行没有这个问题：请求事务收到响应就返回，仍按上面的写法，在 `startTxLifeCycle` 结束时写。

### 6.3 UPF（`NFs/upf/pfcpiface`，容器 `pfcp-agent`）

日志包放在 `NFs/upf/internal/pfcplog`，模块是 `github.com/omec-project/upf-epc`。pfcpiface 用 `golang:1.27.1` 编译（`NFs/upf/Dockerfile` 的 `pfcp-build` 阶段）。

**rx 行**：SMF 发来的请求。

| 字段 | 取点 |
|---|---|
| `req_recv` | `conn.go` `Serve` 读循环里 `pConn.Read` 返回（:229） |
| `req_deq` | 留空。Aether UPF 没有用户态队列，读包、处理、回包都在同一个 goroutine 里 |
| `rsp_start` | `messages.go` `SendPFCPMsg` 入口（:161） |
| `rsp_written` | `pConn.Write` 返回（:178） |
| `done` | `HandlePFCPMsg` 返回（`conn.go:251`） |
| `fp_start`、`fp_done` | 包住 3 个会话 handler 对 datapath 的调用（`upf.SendMsgToUPF` / `upf.SendMsgToUPFWithCompletion`）：把这次请求的规则装进或删出 bessd 的开始和结束。位置见下 |

关于 `fp_start` / `fp_done`：
- 这一步给每条 PDR/FAR/QER 起一个 gRPC goroutine，然后在 `GRPCJoin`（`bess.go:1860`）上等全部完成；在 bessd 里，这些 RPC 拿同一把锁串行执行。它很可能是 UPF 本地时间的大头。
- **打点位置（11-30 改）**：原计划写的是包住 `bess.go:169` 的 `SendMsgToUPFWithCompletion`。但 bess 对象由所有 SMF 对端共用，在它里面分不出当前是哪个 PFCPConn 的哪条请求，所以改在 `messages_session.go` 的调用点打点：

  | handler | 调 datapath 的行 |
  |---|---|
  | `handleSessionEstablishmentRequest`（:26） | :196；失败回滚 :203 |
  | `handleSessionModificationRequest`（:262） | :516、:521（回滚）、:528、:592 |
  | `handleSessionDeletionRequest`（:614） | :668 |

  - 这些调用都在 PFCPConn 的读 goroutine 上同步执行。每处调用前后各取一次时间，写进 pConn 上"当前这条请求"的 Record。Record 只有读 goroutine 访问，不用加锁。
  - 一条请求里调了几次 datapath 时，`fp_start` 取第一次调用的开始，`fp_done` 取最后一次调用的结束。
  - `conn.go:295`（连接关闭时批量删会话）和 `messages_session.go:828`（处理 Session Report Response）不是 SMF 发来的会话请求，不打点。
- 只有会话建立、修改、删除这三种请求才有这两个字段，其他请求留空。
- 字段加在行尾，不改动已有字段的顺序。

新对端发来的第一个包，是在 node.go 里新对端的 goroutine 中经 `NewPFCPConn`（`conn.go:161`）处理的，这条路径也按同样方式打点。

**tx 行**：UPF 发给 SMF 的请求，分两条路径（11-30 按代码改正：原计划写 Session Report 也经 `sendPFCPRequestMessage`，实际不是）：

| 字段 | Heartbeat、Association Setup（经 `sendPFCPRequestMessage`，`messages.go:189`，发送方等响应） | Session Report Request（`handleDigestReport` 只发不等；响应在读 goroutine 的 `handleSessionReportResponse` 里处理） |
|---|---|---|
| `send_start` | `sendPFCPRequestMessage` 入口 | 发送前 |
| `req_written` | 第一次写返回 | 写返回 |
| `rsp_recv` | 读 goroutine 收到响应，进入 `handleIncomingResponse`（`messages_conn.go:91`） | 读 goroutine 收到响应的时刻 |
| `done` | `GetResponse` 返回 | `handleSessionReportResponse` 返回 |
| `attempts` | 写了几次 | 1 |

Session Report Request 的时间戳在发送时按 seq 暂存（`pConn.pendingTx`），收到响应时补全并写行；一直没收到响应的不写行。

seq 来自 UPF 自己的计数器 `getSeqNum`（`conn.go:322`）。Aether UPF 不对重传的请求去重，所以没有 free5gc 那种 `rx_dup` 行。

### 6.4 不增加时延（R4）

- UPF：每个 SMF 对端只有一个读 goroutine，所有会话在上面串行处理。
- SMF：PFCP 读 goroutine 也只有一个。

这两个 goroutine 上只做两件事：取时间戳（UnixNano），以及非阻塞地发送一个定长的 `Record` 值（复制时不分配内存）。拼 JSON 全部在 writer goroutine 里做，做法同 free5gc 的 pfcplog。队列容量 `1<<13`，满了就丢弃并计数。

`ue_id` 字符串只在 SMF 的 tx goroutine 结束时、以及事件行所在的 SM 上下文 goroutine 上填，不在读 goroutine 上填。

---

## 7. 文件布局、路径和收集

**代码位置**

| 包 | 位置 |
|---|---|
| 日志开关 | `NFs/<nf>/internal/accesslog/switch.go`，8 个 NF 和 upf 各一份，只有一行 `const Enabled = true/false`（R1） |
| accesslog | `NFs/<nf>/internal/accesslog/{accesslog.go,httptransport.go}`，8 个 NF 各一份，只有 `const srcNF` 不同 |
| dbtrace | `NFs/{udr,nrf}/internal/dbtrace` |
| msgtrace | `NFs/amf/internal/msgtrace` |
| pfcplog | `NFs/smf/internal/pfcplog`、`NFs/upf/internal/pfcplog` |

**日志文件**：`/tmp/HTTP_log.txt`、`/tmp/DB_log.txt`、`/tmp/AMF_log.txt`、`/tmp/AMF_worker_log.txt`、`/tmp/PFCP_log.txt`。环境变量 `HTTP_LOG_PATH`、`DB_LOG_PATH`、`NGAP_LOG_PATH`、`WORKER_LOG_PATH`、`PFCP_LOG_PATH` 可以覆盖，和 free5gc 一样。

**构建（11-30 改）**

- `Dockerfile.nf` 和 UPF 的 `NFs/upf/Dockerfile` 都不用改：
  - 开关是源码里的常量，不加 build tag，go.mod 也不加 replace；
  - 新增的 `internal/` 包都在 NF 目录里面，现有的 `COPY NFs/${NF}`（Dockerfile.nf）和 `COPY .`（UPF 的 pfcp-build 阶段）已经会把它们带进去；
  - 编译用的仍是镜像里的 `golang:1.27.1`。NF 和 UPF 的 go.mod 要求 `go 1.26.0`，满足。
- `build_aether_images.sh` 只加一段开关检查，见 7.1。**tag 不自动加后缀**（11-30 定），仍然完全由参数决定。
- `apply_aether_images.sh` 不用改。
- `Update_Aether/README.md` 加一句：编译前先确认 9 个开关的值，build 开头会打印出来。
- 本地编译（§8 第 1 步）要用 Go ≥ 1.26，以前本地用的 go1.25.5 不够，要另外下载 go1.27.1。

### 7.1 build 脚本的改动：检查 9 个开关是否一致

- 编译前读 8 个 NF 和 upf 的 `internal/accesslog/switch.go`，取出 `const Enabled = true|false` 的值，打印出来。
- 有文件缺失或格式不对、或者各 NF 的值不一致，就报错退出，不编译。这样 9 个开关效果上就是一个总开关，不会编出一部分 NF 开、一部分 NF 关的镜像。
- 不改 tag。开日志和关日志的镜像要用不同的 tag，由自己在参数里起名区分（例如 `NF8HTTP_1201logON`），否则 apply 时分不清。

加在 `UPF_SRC=...` 那一行之后（这时 `SRC` 已经定义好）：

```bash
# Log switch: one "const Enabled = true|false" per NF in internal/accesslog/switch.go.
# All 9 (8 NFs + upf) must agree. The tag is NOT changed: name logs-on / logs-off builds yourself.
LOG=""
for d in $NFS upf; do
  f="$SRC/NFs/$d/internal/accesslog/switch.go"
  v=$(sed -n 's/^const Enabled = \(true\|false\)[[:space:]]*$/\1/p' "$f" 2>/dev/null || true)
  [ -n "$v" ] || { echo "ERROR: no 'const Enabled = true|false' line in $f"; exit 1; }
  [ -z "$LOG" ] || [ "$v" = "$LOG" ] || { echo "ERROR: log switch differs: $f is $v, earlier NFs are $LOG"; exit 1; }
  LOG=$v
done
echo "logs: Enabled = $LOG in all 9 (tag $TAG)"
```

- `[[:space:]]*` 允许行尾有空格或 Windows 换行符 `\r`。
- `|| true` 不能省：脚本开了 `set -e`，文件不存在时 sed 返回非 0，没有它脚本会不打印错误就直接退出。
- 这段要等 P0 加了 9 个 `switch.go` 之后才能放进脚本，否则现有代码编不了。所以和 P0 一起提交。

**收集脚本**

新增 `cloudlab/K8s/Deploy_Aether/collect_HTTPDBAMFPFCPlog_Aether.sh`，清空和收集的逻辑照抄 free5gc 1122 的脚本：
- namespace 是 `aether-5gc`；
- NF 用 `kubectl exec deploy/<nf> -c <nf>`；
- UPF 用 `kubectl exec upf-0 -c pfcp-agent`。

注意：`apply_aether_images.sh`（helm upgrade）和 `set_aether_maxprocs.sh` / `set_aether_noGC.sh` 都会重建 pod，`/tmp` 里的日志会随之丢失。必须先收集，再执行这些脚本。

---

## 8. 验证

1. **本地编译**：用 Go 1.27.1 交叉编译 9 个 NF（8 个控制面 NF 和 pfcpiface），开关设为 `true`、`false` 各编一次，两种都要编译通过；再跑各 NF 已有的单测。
2. **集群两组镜像**（同一份代码，只差开关，用 §7.1 的 build 脚本编）：

   | 镜像 | 开关 | 日志 |
   |---|---|---|
   | B | `false` | 无（编译出的代码和现在的镜像只差被删掉的日志分支） |
   | C | `true` | 全开 |

   B 和 C 用不同的 tag，自己起名区分。

   - 两组跑同样的 RQ 序列，每组至少重复 3 次。之前同配置的单次 run 之间差过 2 倍，所以必须重复。
   - 比较 UE 注册时延的均值和分位数、各 NF 的 CPU、GC 次数。
   - B 和现在的镜像各跑一次，确认两者没有差别。
   - 验收标准：C 和 B 的差距在重复之间的波动范围以内。
3. **日志审计**（项目同 free5gc 0914 的审计）：
   - `Dropped()`、`LineReallocs()` 都为 0；
   - 客户端行和服务端行的配对率：办法 A 按 req_id 应为 100%，办法 B 统计配不上和配歧义的比例；
   - `wrote_headers`、`wrote_time`、`got_first_byte` 为空的行数；
   - DB 行 ue_id 非空的比例；
   - AMF_log 每个 UE 有 UL、DL 各 3 行；
   - PFCP 的 tx 行和 rx 行按方向 + seq 能 join 上。
   - SMF 的 `pfcp_result_consumed` 事件行都能按 `lseid` 接到 tx 行上；UPF 会话类请求的 rx 行都有 `fp_start` / `fp_done`。

---

## 9. 风险和可选优化

- **httptrace 本身的开销**：
  - 每个请求要为 trace 结构和新的 context 各分配一次；
  - 设了 `GotConn` 回调后，标准库会在每次尝试时多拿一次连接锁 `cc.mu`（`transport.go:3151-3166`）。读循环也用这把锁；
  - free5gc 用的 x/net 走的是同一段代码，开销相同。
- **以后如果确实需要 M/M2、G、W、recvwhole**：只能改 HTTP/2 代码，见 §0 第 1 条里已放弃的两种做法。
- **单个 channel 的锁竞争**：如果 C 比 B 慢，而且 trace 显示 enqueue 的地方被拉长，可以把队列分成 N 个 channel，按 atomic 计数轮询放入，writer 用 select 同时读这 N 个。写者仍然只有一个。
- **同步拼 JSON（R8）**：可以改成 pfcplog 的做法，把定长 struct 交给 writer 去拼。代价是 uri 等字符串含指针，GC 扫描会多一些。
- **body 嗅探**：可以把 `json.Unmarshal` 改成字节扫描，输出不变。

---

## 10. 实施顺序

每一步单独提交、单独出一个镜像 tag：

0. **P0**（11-30 加）：8 个 NF 和 upf 各加 `internal/accesslog/switch.go`（R1），同时按 §7.1 改 build 脚本和 README。后面各步的日志代码都只读这个开关。
1. **P1**：HTTP_log（8 个 NF 的客户端和服务端），出开关为 `false` 的镜像 B 和开关为 `true` 的镜像 C1，审计配对率。
2. **P2**：DB_log（UDR、NRF，§4）。
3. **P3**：AMF_log + AMF_worker_log。
4. **P4**：PFCP_log（SMF + UPF，§6），要等 UPF 部署后才能验证。
5. **P5**：收集脚本，以及 Aether 版的 ACCESSLOG 文档。

---

## 11. 需要你决定

HTTP_log 的内容 2026-11-26 暂定为 §3 现状，以下两项先搁置，等以后回到 HTTP 部分时再定：

1. 客户端和服务端的行怎么配对：办法 A 加请求头 `X-Ty-Req-Id`，还是办法 B 不加头、按 conn+uri+时间配对（§3.2）？
2. §3.5 的两项可选内容（连接开关事件、body 读完时刻）要不要加？

已决定（2026-11-25 / 11-26）：
- 不改、不换 Aether 的 HTTP/2 代码；
- 保留 Aether 的 TLS 加密，不改成不加密的 HTTP/2（11-26）；
- NSSF 加日志；
- DB_log 给所有访问 Mongo 的 NF 加，字段同 free5gc；当前是 UDR、NRF（§4，11-26）；
- PFCP_log 给 SMF、UPF 加，包括 SMF 的"结果被取走"事件行和 UPF 的 `fp_start` / `fp_done`（§6，11-26）；
- 日志开关只分有 / 没有，每个 NF 一个编译期常量，9 个必须一致，由 build 脚本检查并打印，不自动改 tag（R1、§7.1，11-30）；
- 不考虑重传（§6.1，11-30）。

---

## 附：Aether 和 free5gc 的 HTTP/2 有哪些不同（2026-11-26 核对）

**库的代码**

- free5gc 用 x/net v0.47.0（TYcustom 加了打点），Aether 用 go1.27.1 自带的 `net/http/internal/http2`。
- 拿 go1.27.1 的 `server.go` / `transport.go` 和 x/net v0.47.0 原版（free5gc 提交 78a9ac8）逐行 diff：
  - 两个文件各约 20% 的行不同，看到的主要是类型改名（`ClientRequest` / `ServerRequest` 代替 `*http.Request`）、配置接口、测试钩子；
  - 每条连接的 goroutine 和 channel 结构相同：客户端每条连接一个读循环和一把 `reqHeaderMu`；服务端每条连接一个 readFrames 和一个 serve，每个请求起一个 handler goroutine；readFrameCh 无缓冲，wantWriteFrameCh 容量 8；
  - 每条连接最大并发流 250、流控窗口（连接 1 GiB / 流 4 MiB）相同；
  - 逐行逻辑没有全部核对。

**已确认的不同**

| | free5gc | Aether |
|---|---|---|
| Go 版本 | 1.25.x（go.mod 要求 ≥ 1.25.5） | 1.27.1 |
| 加密 | 不加密（h2c）：chart 里 `sbi.scheme: http` | TLS：chart 里 `sbi.scheme: https` |
| 服务端写调度器（多个流同时要发帧时，先发谁） | 轮询（x/net v0.47 默认，`server.go:478`） | RFC 9218 优先级调度（go1.27.1 默认，`server.go:294-299`）。只有设置 `http.Server.DisableClientPriority = true` 才会改成轮询，Aether 没有设置 |
| 服务端入口 | 标准库 `http.Server` 先读到 h2c 前言，再交给 x/net 的 h2c 包接管连接 | TLS 握手时用 ALPN 协商出 h2，直接交给内部的 HTTP/2 |
| 客户端结构 | 直接用 x/net `http2.Transport` | 标准库 `http.Transport` 负责 TLS 拨号和协商 h2，再交给内部的 HTTP/2 |
| 服务端关闭空闲连接 | 500 ms（TYcustom 改的） | 60 s（`http2_util.NewServer`） |
| 客户端 PING 探活 | 连接 1 s 没收到数据就发 PING，3 s 内没回应就断开 | 不发 |
| 每对 NF 的连接数 | 8 | AMF/AUSF/UDM/UDR/PCF/NRF 是 8；SMF/NSSF 是 1 |

**TLS 的开销落在哪里**（从代码结构推断，未测量）

- 客户端：请求头是在持有 `reqHeaderMu` 和连接写锁时写进 socket 的，所以加密也发生在锁内。
- 服务端：readFrames goroutine 从 TLS 连接读，解密在它身上；发响应的 goroutine 写 TLS 连接，加密在它身上。

这些位置都是每条连接的串行点。

**写调度器差异的影响**（推断，未测量）

SBI 请求方不发 RFC 9218 优先级，所有流的优先级相同。这种情况下，优先级调度器会先把一个流发完、再发下一个；轮询调度器则按帧轮流发。SBI 的响应大多只有一帧，预计差别很小。
