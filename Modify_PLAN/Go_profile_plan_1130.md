# Aether 6.1.2 TYcustom：打开 Go profile 接口和强制 GC 接口的计划（2026-11-30）

状态：12-01 已按本计划改完代码和脚本（P1、P2、P3），未提交，集群上还没验证。§8 的第 1、2 步和第 4 步的本地部分已做完。12-01 加了 §6：采集脚本、强制 GC 脚本，以及部署脚本的改动。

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

**脚本**（§6，12-01 加）：在 `cloudlab/K8s/Deploy_Aether/` 新写 `trace_allgoprofile_aether.sh`（照 free5gc 的 `trace_cpu_sche_block_mutex_allNF_gctrace_allocM.sh` 改）和 `force_gc_allNF_aether.sh`，并改 `Deploy_Aether_K8s.sh`，把这两个脚本传到 K8s 节点的 `~/`。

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

## 6. 实验脚本（12-01 加）

三个文件都在 `cloudlab/K8s/Deploy_Aether/`：

| 文件 | 改动 | 作用 |
|---|---|---|
| `trace_allgoprofile_aether.sh` | 新写 | 在一轮负载期间，采集每个 NF `:6060` 上的 Go profile |
| `force_gc_allNF_aether.sh` | 新写 | 让每个 NF 的每个 pod 做一次完整 GC，全部做完才返回 |
| `Deploy_Aether_K8s.sh` | 修改 | 把上面两个脚本传到 K8s 节点的 `~/` |

两个新脚本都在 K8s 节点上运行。和 free5gc 的脚本一样，它们只用 kubectl 查 pod 信息（和读 gctrace 日志），用 curl 直接访问 pod IP 的 `:6060`；不用 kubectl exec，也不重启 pod。

### 6.1 `trace_allgoprofile_aether.sh`

照 `cloudlab/K8s/trace_cpu_sche_block_mutex_allNF_gctrace_allocM.sh` 改。用法、采集顺序、输出文件名和格式都不变，free5gc 的分析方法可以直接用：

```bash
./trace_allgoprofile_aether.sh 15 RQ1000_UE1000     # <窗口秒数> [label]
```

**和 free5gc 脚本相同的部分**：
- 顺序：PRE 快照 → 打开 N 秒的 CPU profile + trace 窗口 → 窗口一结束就取 AFTER 快照 → 等 trace 下载完 → 从 pod 日志取 gctrace 行；
- 累计量（schedstat、block、mutex、`heap?debug=1` 里的 MemStats、allocs）在 PRE、AFTER 各取一次；区间量（CPU profile、trace）只在窗口内取一次；
- 输出：每个 NF 17 个文件（`sched_/block_/mutex_/heap_/allocs_/meta_<nf>_{pre,after}_<label>`、`trace_<nf>_<label>.{out,json}`、`cpu_<nf>_<label>.{pb.gz,json}`、`gctrace_<nf>_<label>.log`），每轮再加一个 `window_<label>.json`；默认放在 `~/prof_trace`；
- setup 阶段的检查：用 `cmdline` 探测 `:6060`；schedstat 有没有；block、mutex 有没有样本；`heap?debug=1` 里有没有 `# TotalAlloc`；`MemProfileRate` 是不是 0；
- 已有同名 label 的文件就拒绝运行；最后打印每个累计量实际覆盖的时间区间和 MemStats 的差值。

**要改的部分**：

| 项 | free5gc 脚本 | Aether 脚本 |
|---|---|---|
| namespace | `free5gc` | `aether-5gc` |
| 找 pod | 先按 label `app.kubernetes.io/name=<nf>` 找，找不到再按名字匹配；取第一个 pod | 按 label `app=<nf>` 找（chart `_helpers.tpl` 的 `metadata_labels`，UPF 也是 `app=upf`），跳过正在删除的 pod。某个 NF 有不止一个 pod 时，列出这些 pod 后退出，不悄悄只采第一个 |
| 默认 NF | `amf ausf udm udr pcf smf upf nssf chf` | `amf ausf udm udr pcf nrf smf nssf`：Aether 没有 CHF；加上 NRF（本计划给 NRF 也打开了采样）；UPF 现在没部署，所以不放进默认，部署后用 `NFS="... upf"` 加上 |
| 允许的 NF | 上面 9 个 | `amf ausf udm udr pcf nrf smf nssf upf` |
| gctrace 检查 | pod spec 里没有 `GODEBUG=...gctrace=1` 就拒绝运行（默认 `REQUIRE_GCTRACE=1`） | 检查方法不变，默认改成只警告（`REQUIRE_GCTRACE=0`）。原因：现在只有 `set_aether_noGC.sh` 会设 `GODEBUG=gctrace=1`，它的 `gc-on` 会把这个变量去掉，所以 GC 打开的实验都没有 gctrace；默认拒绝的话，每次都得手动把开关设成 0 |
| 从哪个容器取 gctrace | `--all-containers` | 只取 NF 自己的容器：`-c <nf>`；UPF 是 `-c pfcp-agent`（UPF pod 里另外还有 bessd 等 4 个容器） |
| 头部注释 | 各代镜像的历史（1002v8、1026、profON 等），以及 upf 用 go1.21.8、trace 是旧格式 | 删掉这些历史，改成：需要 P1/P2 之后的镜像（有 `debug_6060.go`）；9 个 NF 都用 go1.27.1 编译，trace 格式相同；schedstat 的代码在 `debug_6060.go` 里；强制 GC 用 `force_gc_allNF_aether.sh` |
| 基线说明 | 引用 free5gc 0904 的基线数字 | Aether 没有现成的基线：同一个 RQ 另跑一轮不开本脚本的，比较 PacketRusher 时延和 HTTP_log |

注意：
- 旧镜像（只有 `gc_trigger.go`）的 `:6060` 上没有 pprof，`cmdline` 探测会失败，脚本在 setup 阶段就退出，并提示镜像不对。
- schedstat 的 `count`、`total_sec` 要乘 8，依据是 runtime 的 `gTrackingPeriod = 8`：go1.25 在 `runtime/runtime2.go:516`；go1.27.1 在 `runtime/runtime2.go:600`，仍是 8（12-01 核对）。

### 6.2 `force_gc_allNF_aether.sh`

```bash
./force_gc_allNF_aether.sh && ./trace_allgoprofile_aether.sh 15 RQ1000_UE1000
```

- 对每个 NF 的每个运行中的 pod（有多个副本就全部做）请求 `GET http://<podIP>:6060/gc`。`/gc` 要等 `runtime.GC()` 做完才回复，所以脚本返回时所有 GC 都已经结束；
- 每个 pod 打印一行：NF、pod、`gogc`、`auto_gc`、GC 前后的 heap（MiB），都取自 `/gc` 的回复；
- 只在两种情况下算失败：某个 NF 没有运行中的 pod；某个 pod 的请求失败。出现任何一种都打印 `GC NOT CONFIRMED` 并 exit 1；
- GC 开着、关着都能用：不检查 `gogc` 是不是 off，也不检查 `auto_gc` 是不是 0；
- 默认 NF 同 §6.1（`nrf amf ausf nssf pcf smf udm udr`），可以用 `GC_NFS` 改；UPF 部署后再加 `upf`；
- 现在的 noGC 镜像（`gc_trigger.go`）已经有 `/gc`，所以这个脚本不用等 P1 就能用。

和 `Update_Aether/noGC/force_gc_allNF.sh` 的关系：那个脚本只用于 noGC 实验。只要 GC 没关（`gogc` 不是 off），或者进程自己做过 GC（`auto_gc>0`），它就判失败，用来确认 noGC 设置还在。noGC 实验继续用它，新脚本不取代它。

和 free5gc 的 `force_gcon_allNF.sh` 的区别：free5gc 请求的是 `heap?gc=1`，而且每个 NF 只做第一个 pod；这里请求 `/gc`（回复里直接有 `gogc`、`auto_gc`，不用解析 MemStats），并且每个 pod 都做。

### 6.3 `Deploy_Aether_K8s.sh`

照 `Free5gc_K8s_Setup.sh` 里 `HOME_FILES` 的做法改：

1. Config 区加：
   ```bash
   # Experiment tools: uploaded to the remote home, not run.
   HOME_FILES=(
     "${SCRIPT_DIR}/trace_allgoprofile_aether.sh"   # Go profiles of every NF over one run (:6060)
     "${SCRIPT_DIR}/force_gc_allNF_aether.sh"       # one full GC in every NF pod (:6060/gc)
   )
   ```
2. Step 0：本地文件检查的循环里加上 `"${HOME_FILES[@]}"`；远端命令检查里加上 `curl`，因为两个脚本都用 curl 访问 pod IP。
3. Step 4：在上传 `collect_HTTPDBAMFPFCPlog_Aether.sh` 之后加：
   ```bash
   echo "[4/9] Local: upload trace / force-GC scripts to ~ (not run)"
   REMOTE_TOOLS=""
   for file in "${HOME_FILES[@]}"; do
     scp -i "$SSH_KEY" "$file" "${REMOTE_HOST}:"
     REMOTE_TOOLS+=" ~/$(basename "$file")"
   done
   run_remote "chmod +x${REMOTE_TOOLS}"
   ```
   scp 的目标写成 `"${REMOTE_HOST}:"`（冒号后面为空，就是登录目录），不写 `~/`。理由见 `Free5gc_K8s_Setup.sh` 第 317-319 行的注释：SFTP 模式的 scp 要服务器支持扩展才会展开 `~`。

---

## 7. 不在本计划里

- **gctrace**：`GODEBUG=gctrace=1` 是 pod 环境变量，不是代码。noGC 模式下 `set_aether_noGC.sh` 已经会设；GC 打开时要另外设（例如 `kubectl -n aether-5gc set env deploy/<nf> -c <nf> GODEBUG=gctrace=1`，会重启 pod，要先改 NRF）。所以 `trace_allgoprofile_aether.sh` 默认只警告（§6.1）。
- **UPF 进 noGC 脚本**：UPF 有了 `/gc`，但 `set_aether_noGC.sh`、`force_gc_allNF.sh` 都不含 UPF；而且现在 UPF 没部署（`omec-user-plane.enable: false`）。等 UPF 部署后再加。§6 两个新脚本的默认 NF 里也不含 UPF。

---

## 8. 验证

1. **本地编译**：用 Go 1.27.1 交叉编译 9 个 NF（GOOS=linux），`profileSampling` 设为 true、false 各编一次。顺便核对 go1.27.1 的 `runtime/runtime2.go` 里 `gTrackingPeriod` 是否仍是 8（§6.1）。
2. **本地跑一次**：写一个只含 `debug_6060.go` 的小程序，依次请求每个接口，确认：
   - `/gc` 的回复和原来一样有 4 行；
   - `/debug/pprof/heap?gc=1` 之后 MemStats 里的 `NumForcedGC` 加 1；
   - `/debug/schedstat` 返回含 `count` 的 JSON；
   - 制造一些锁竞争后，`/debug/pprof/mutex?debug=1` 有样本。
3. **集群上**（8 个 NF；UPF 等部署后）：
   - `Update_Aether/noGC/force_gc_allNF.sh` 照常通过；
   - 每个 NF 的 `:6060/debug/pprof/cmdline` 能访问，`/debug/schedstat` 有 `count`；
   - 跑一轮负载后，`mutex`、`block` profile 有样本。
4. **脚本**（§6）：
   - 本地：三个脚本都过一遍 `bash -n`；用第 2 步的小程序加一个假的 kubectl，把两个新脚本各跑一遍，确认输出的文件名、JSON 字段和 free5gc 脚本的一致；
   - 集群：跑完 `Deploy_Aether_K8s.sh` 后，`~/` 下有这两个脚本且可执行；`force_gc_allNF_aether.sh` 对 8 个 NF 都打印 done；空闲时跑一次 `trace_allgoprofile_aether.sh 5 test`，每个 NF 17 个文件都在，外加 `window_test.json`。

---

## 9. 实施顺序

1. **P1**：8 个控制面 NF 的 `gc_trigger.go` → `debug_6060.go`，改 §3.4 的注释，出镜像，按 §8 验证。
2. **P2**：UPF 加 `debug_6060.go`，跟 P1 同一次 build（build 脚本每次都会编 UPF），等 UPF 部署后再验证。
3. **P3**：§6 的三个文件。`force_gc_allNF_aether.sh` 只用到 `/gc`，现在的镜像就能用，可以先做；`trace_allgoprofile_aether.sh` 要等 P1 的镜像上线后，才能在集群上验证。

和日志计划（`Log_PLAN_1125.md`）相互独立，可以放进同一个镜像。两个开关也各管各的：日志开关是 `internal/accesslog/switch.go` 的 `Enabled`，采样开关是 `debug_6060.go` 的 `profileSampling`。
