# Aether 6.1.2 TYcustom：打开 Go profile 接口和强制 GC 接口的计划（2026-11-30）

状态：只是计划，代码还没改。

参考实现是 `Free5gc-TYcustom` 每个 NF 的 `cmd/main.go`（[profON 1122] 那几段）和 `internal/accesslog/schedstat.go`，以及采集脚本 `cloudlab/K8s/trace_cpu_sche_block_mutex_allNF_gctrace_allocM.sh`。

下文的行号都以当前工作区为准，实施时要重新核对。

---

## 0. 结论

**目标**：让我们关注的 9 个 NF 都在 `:6060` 端口上提供同一套接口：
- Go profile：`/debug/pprof/*`，包括 CPU、heap、allocs、goroutine、mutex、block、trace；
- 调度延迟：`/debug/schedstat`，JSON 格式和 free5gc 完全一样；
- 强制 GC：保留 Aether 现有的 `/gc`，同时 free5gc 的用法 `/debug/pprof/heap?gc=1` 也能用。

9 个 NF：AMF、AUSF、UDM、UDR、PCF、NRF、SMF、NSSF，以及 UPF 的 `pfcp-agent`（Go 写的 pfcpiface）。UPF 的数据面 `bessd` 是 C++，不在范围内。

**做法**：每个 NF 的 package main 里放一个文件 `debug_6060.go`，由它独占 `:6060`。8 个控制面 NF 用这个文件替换现有的 `gc_trigger.go`，UPF 新加这个文件。

**不改的东西**：不改 GC 设置（GOGC、GOMEMLIMIT 仍然只由 pod 环境变量决定）；不改 `MemProfileRate`；不改 Dockerfile、build / apply 脚本、chart。

---

## 1. 现状对比（2026-11-30 核对）

| | Free5gc-TYcustom | Aether 现在 | Aether 按本计划改完 |
|---|---|---|---|
| pprof 接口 | 10 个 NF 都在 `:6060` 提供 `/debug/pprof/*` | 只有官方代码里的 AMF、SMF 有（`service/init.go` 的 `_ "net/http/pprof"`），开在 `:5001`（chart 默认 debugProfilePort）和指标端口 `:9089` 上；另外 7 个 NF 没有 | 9 个 NF 都在 `:6060` 有；AMF、SMF 原来的 `:5001`、`:9089` 保留不动 |
| mutex / block 采样 | 9 个 NF 打开：`SetMutexProfileFraction(5)`、`SetBlockProfileRate(10000)`；NRF 关着 | 都没打开，mutex、block profile 是空的 | 9 个 NF 都打开，比例同 free5gc；由一个常量控制，可以关（§3） |
| heap / allocs 采样 | Go 默认（每 512 KiB 采一次）；NRF 设成 0（不采） | Go 默认 | 不改，仍是 Go 默认 |
| `/debug/schedstat` | 除 NRF 外都有 | 没有 | 9 个 NF 都有 |
| 强制 GC | `GET :6060/debug/pprof/heap?gc=1` | 8 个控制面 NF 有 `GET :6060/gc`（`gc_trigger.go`）；UPF 没有 | 9 个 NF 都有 `/gc`，`heap?gc=1` 也能用 |

---

## 2. 接口清单（改完后每个 NF 的 `:6060`）

| 路径 | 内容 | 怎么用 |
|---|---|---|
| `/gc` | 做一次完整 GC，等 GC 做完才返回；回复 `gogc`、`auto_gc`、`heap_before`、`heap_after` 四行 | 和现在的 `gc_trigger.go` 完全一样，`Update_Aether/noGC/force_gc_allNF.sh` 不用改 |
| `/debug/pprof/heap?gc=1` | 先做一次完整 GC，再返回 heap profile | free5gc 的 `force_gc_allNF.sh` 用的就是这个 |
| `/debug/pprof/profile?seconds=N` | CPU profile，采 N 秒 | 只有在这 N 秒里才有开销 |
| `/debug/pprof/trace?seconds=N` | runtime 执行 trace，采 N 秒 | 同上 |
| `/debug/pprof/mutex`、`/debug/pprof/block` | 锁竞争、阻塞等待的累计 profile（从进程启动开始累计） | 跑之前和跑之后各取一次，用差值；也可以加 `?seconds=N` 直接取 N 秒内的差 |
| `/debug/pprof/allocs`、`/debug/pprof/heap` | 分配、堆的 profile；`?debug=1` 时文本末尾是 MemStats（TotalAlloc、NumGC 等） | `?debug=1` 会短暂停住整个进程（读 MemStats），只在负载窗口之外取 |
| `/debug/pprof/goroutine` | 当前所有 goroutine 的栈 | |
| `/debug/pprof/cmdline`、`/debug/pprof/symbol`、`/debug/pprof/`（索引页） | pprof 自带 | free5gc 采集脚本用 `cmdline` 探测 :6060 是否可用 |
| `/debug/schedstat` | 调度延迟直方图折算成的累计值：`wall`、`count`、`total_sec`、`goroutines` | 代码和 JSON 格式照抄 free5gc 的 `schedstat.go`，free5gc 的分析脚本能直接用；同样是累计值，用前后差值 |

---

## 3. 代码改动

### 3.1 新文件 `debug_6060.go`（9 份内容相同）

| NF | 位置 | 说明 |
|---|---|---|
| AMF、AUSF、UDM、UDR、PCF、NRF、SMF、NSSF | `NFs/<nf>/debug_6060.go`（package main，和 `multiconn_transport.go` 同一目录） | 用 `git mv gc_trigger.go debug_6060.go` 改名再扩充，保留 `/gc` 的历史 |
| UPF | `NFs/upf/cmd/pfcpiface/debug_6060.go`（package main，和 `main.go` 同一目录） | 新加 |

文件内容（示意，实施时补全）：

```go
// SPDX-License-Identifier: Apache-2.0
//
// TYcustom :6060 debug port (11-30, replaces gc_trigger.go):
//   /gc                  one full GC on demand (unchanged from gc_trigger.go)
//   /debug/pprof/*       Go pprof, including heap?gc=1 (forced GC, free5gc style)
//   /debug/schedstat     scheduler-latency fold, same JSON as Free5gc-TYcustom
// This file changes no GC setting: GOGC / GOMEMLIMIT come only from the pod environment.

package main

import (
	"net/http"
	"net/http/pprof"
	"runtime"
	// ... fmt, os, encoding/json, math, runtime/metrics, sync, time
)

// profileSampling: true = mutex and block profiles collect samples (same rates as
// Free5gc-TYcustom); false = they stay empty and the runtime samples exactly as
// before this file existed. The endpoints below are served either way.
const profileSampling = true

func init() {
	if profileSampling {
		runtime.SetMutexProfileFraction(5) // sample ~1/5 of mutex contention events
		runtime.SetBlockProfileRate(10000) // sample a blocking event ~every 10us blocked
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/gc", forceGC) // forceGC: body unchanged from gc_trigger.go
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("/debug/schedstat", schedStat) // copied from free5gc schedstat.go
	go func() {
		if err := http.ListenAndServe(":6060", mux); err != nil {
			fmt.Fprintln(os.Stderr, "TYcustom :6060:", err)
		}
	}()
}
```

要点：
- **一个端口、一个 mux**：`:6060` 现在已经被 `gc_trigger.go` 占用（它自己的 mux，只有 `/gc`），所以不能再像 free5gc 那样另起一个监听，只能把 pprof 和 schedstat 挂到同一个 mux 上。
- **`heap?gc=1` 不用另写**：`pprof.Index` 会把 `/debug/pprof/heap` 交给 pprof 自带的处理函数，参数 `gc>0` 时它先调 `runtime.GC()`（go1.27.1 `net/http/pprof/pprof.go:261-263`）。
- **采样在 `init()` 里设置**：package main 的 `init()` 在 `main()` 之前运行，所以 NF 启动后的所有锁竞争和阻塞都会被记下来，和 free5gc 在 `main()` 第一行设置效果一样。
- **schedstat**：照抄 free5gc `internal/accesslog/schedstat.go` 的 `SchedSnapshot`（读 runtime/metrics 的 `/sched/latencies:seconds` 和 `/sched/goroutines:goroutines`，go1.27.1 都有），handler 改成挂在我们的 mux 上，不再注册到默认 mux。只在有人请求时读一次，平时不运行。
- **`forceGC` 原样保留**：`/gc` 的行为、回复格式都不变。

### 3.2 采样开关 `profileSampling`

- **控制什么**：只控制 mutex、block 两种采样。接口本身（含 `/gc`）不管开关是什么都在。
- **为什么只有这两项要开关**：其他几项平时没有开销。CPU profile、trace 只在 `?seconds=N` 窗口内运行；heap/allocs 采样是 Go 默认、现在就开着；schedstat 用的调度统计是 runtime 本来就在做的。mutex/block 采样则从进程启动起一直在付开销（§4）。
- **设为 `false` 时**：runtime 的采样状态和现在的镜像完全一样，只多一个空闲的监听（现在的 `gc_trigger.go` 本来也有）。
- 每个 NF 一份，9 份。build 脚本不检查它（和日志开关不同）。

### 3.3 一个副作用（无害）

`net/http/pprof` 只要被 import，它的 `init()` 就会把 `/debug/pprof/*` 注册到 Go 的默认 mux（`pprof.go:95-104`）。Aether 各 NF 的指标服务器用的正是默认 mux（AUSF、UDM、UDR、PCF、NRF、NSSF 是 `:8080`，AMF、SMF 是 `:9089`），所以这些端口上也会多出 `/debug/pprof`。
- 只是多一个能访问的路径，没人请求就没有开销；
- AMF、SMF 现在就是这样（官方代码已经 import 了 pprof）；
- UPF 的 HTTP 服务用自己的 mux（`pfcpiface.go:66`），不受影响。

### 3.4 其他文件

- `Update_Aether/noGC/force_gc_allNF.sh` 第 6 行注释里的 `gc_trigger.go` 改成 `debug_6060.go`。脚本逻辑不变。这是仓库里唯一提到 `gc_trigger.go` 的地方（计划文件除外）。
- Dockerfile、build / apply 脚本、chart 都不用改：
  - 8 个 NF 的新文件在 NF 根目录，`Dockerfile.nf` 的 `COPY NFs/${NF}` 会带上；UPF 的新文件在 `cmd/pfcpiface/`，UPF Dockerfile 的 `COPY .` 会带上；
  - 只用标准库，不加依赖，go.mod 不变；
  - 在 pod 里访问 `:6060` 不需要在 chart 里声明端口。UPF pod 里已用的端口是 8080、8000、10514 和 PFCP 的 8805，`:6060` 空着，也没有用 hostNetwork。

---

## 4. 对控制面时延的影响

| 项 | 什么时候有开销 | 说明 |
|---|---|---|
| `:6060` 监听和所有接口 | 有人请求时 | 平时监听 goroutine 只是等连接 |
| CPU profile / trace | 只在 `?seconds=N` 窗口内 | 采集时有开销（CPU profile 每秒 100 次信号采样；trace 记录每次调度事件）。free5gc 的做法是拿同一轮的 HTTP_log 和不采 profile 的基线比 |
| `heap?debug=1`、`/gc` | 被请求时 | 读 MemStats 会短暂停住整个进程；`/gc` 做一次完整 GC。只在负载窗口之外调用 |
| mutex / block 采样 | **一直有** | 每次锁竞争、每次 goroutine 阻塞，runtime 都要判断是否采样，采中的要回溯调用栈。free5gc 从 1122 起一直开着，开销没有单独测过 |
| heap / allocs 采样 | 一直有，但和现在一样 | Go 默认值，本计划不改 |
| schedstat | 被请求时 | 只读一次 runtime 已有的统计 |

**实验时要注意**：
- 比较两组镜像时（例如日志计划里的 B/C 组），两组的 `profileSampling` 必须一样，否则差别里混进了采样开销。
- 要测"完全不采 profile"的基线，就把 `profileSampling` 设成 `false` 再编一个镜像。

---

## 5. 怎么访问

在 K8s 节点上，两种方式都行：

```bash
# 1) kubectl exec + wget（现在 force_gc_allNF.sh 的方式；8 个 NF 镜像和 UPF 的 pfcp 镜像都是 alpine，自带 busybox wget）
kubectl -n aether-5gc exec deploy/udr -c udr -- wget -q -O - http://127.0.0.1:6060/debug/schedstat
kubectl -n aether-5gc exec upf-0 -c pfcp-agent -- wget -q -O - http://127.0.0.1:6060/gc

# 2) 直接访问 pod IP（free5gc 采集脚本的方式，适合下载二进制 profile）
ip=$(kubectl -n aether-5gc get pod -l app=udr -o jsonpath='{.items[0].status.podIP}')
curl -fsS -o cpu_udr.pb.gz "http://$ip:6060/debug/pprof/profile?seconds=15"
curl -fsS -o mutex_udr_pre.pb.gz "http://$ip:6060/debug/pprof/mutex"
```

---

## 6. 不在本计划里

- **采集脚本**：可以照 free5gc 的 `trace_cpu_sche_block_mutex_allNF_gctrace_allocM.sh` 改一个 Aether 版。要改 namespace（`aether-5gc`）、选 pod 的 label（Aether 是 `app=<nf>`）、NF 列表（加 nrf，UPF 单独处理）。等接口上线后再做。
- **gctrace**：`GODEBUG=gctrace=1` 是 pod 环境变量，不是代码。noGC 模式下 `set_aether_noGC.sh` 已经会设；GC 打开时要另外设。
- **UPF 进 noGC 脚本**：UPF 有了 `/gc`，但 `set_aether_noGC.sh`、`force_gc_allNF.sh` 都不含 UPF；而且现在 UPF 没部署（`omec-user-plane.enable: false`）。等 UPF 部署后再加。

---

## 7. 验证

1. **本地编译**：用 Go 1.27.1 交叉编译 9 个 NF（GOOS=linux），`profileSampling` 设为 true、false 各编一次。
2. **本地跑一次**：写一个只含 `debug_6060.go` 的小程序，依次请求每个接口，确认：
   - `/gc` 的回复和原来一样有 4 行；
   - `/debug/pprof/heap?gc=1` 之后 MemStats 里的 `NumForcedGC` 加 1；
   - `/debug/schedstat` 返回含 `count` 的 JSON；
   - 制造一些锁竞争后，`/debug/pprof/mutex?debug=1` 有样本。
3. **集群上**（8 个 NF；UPF 等部署后）：
   - `Update_Aether/noGC/force_gc_allNF.sh` 照常通过；
   - 每个 NF 的 `:6060/debug/pprof/cmdline` 能访问，`/debug/schedstat` 有 `count`；
   - 跑一轮负载后，`mutex`、`block` profile 有样本。

---

## 8. 实施顺序

1. **P1**：8 个控制面 NF 的 `gc_trigger.go` → `debug_6060.go`，改 §3.4 的注释，出镜像，按 §7 验证。
2. **P2**：UPF 加 `debug_6060.go`，跟 P1 同一次 build（build 脚本每次都会编 UPF），等 UPF 部署后再验证。
3. **P3**（可选）：Aether 版的采集脚本（§6）。

和日志计划（`Log_PLAN_1125.md`）相互独立，可以放进同一个镜像。两个开关也各管各的：日志开关是 `internal/accesslog/switch.go` 的 `Enabled`，采样开关是 `debug_6060.go` 的 `profileSampling`。
