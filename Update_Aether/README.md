# 改了 Aether 代码之后：编译镜像 → 部署到 K8s

- 机器 A：编译机，需要能上网（没装 docker 的话，build 脚本会自动安装）
- 机器 C：xiaoxin，本地 WSL，负责在 A 和 B 之间中转文件
- 机器 B：K8s 节点，已经用 `Deploy_Aether_K8s.sh` 部署过 Aether，所以 `/local/aether/` 下已有 `aether-sdcore-values.yaml` 和 `aether_webui.py`

本文件夹在仓库里，A 上 `git pull` 时会随代码一起拿到，不用另外传。

| 文件 | 在哪台机器用 | 作用 |
|---|---|---|
| `Dockerfile.nf` | A | 编译单个 NF 的镜像。build context 是仓库根目录 |
| `build_aether_images.sh` | A | 参数是 tag。逐个编译 `NFS` 里列的 NF，再用 `NFs/upf/Dockerfile` 编译 UPF 的 `upf-bess`、`upf-pfcp` 两个镜像，最后打成一个 tar 包 `/local/aether-<tag>.tar` |
| `apply_aether_images.sh` | B | 参数是 tar 包。把镜像导入 K8s，执行 helm upgrade 换成新 tag，UPF 也一起换，再等 NF 重新注册到 NRF |

下面以 tag `NF8HTTP_1108` 为例，`<A>`、`<B>` 换成两台机器的地址。

## 1. C：提交代码

两个脚本开头的 `NFS` 固定是 8 个 NF：`amf ausf udm udr pcf nrf nssf smf`。每次都编译、替换这 8 个，不管这次改了哪几个，所以不用改 `NFS`。

tag 也不用改脚本，第 2 步编译时作为参数传入。

```bash
cd /mnt/d/UB/Nemo/5GC_project/code/Aether_6.1.2_TYcustom
git add -A && git commit -m "..." && git push
```

## 2. A：拉代码、编译

```bash
cd /local
git clone https://github.com/kebZhang/Aether_6.1.2_TYcustom.git   # 第一次
# 以后： cd /local/Aether_6.1.2_TYcustom && git pull
cd /local/Aether_6.1.2_TYcustom/Update_Aether
./build_aether_images.sh NF8HTTP_1108
```

参数就是 tag，每次编译都用一个新的 tag。编译完会生成 `/local/aether-NF8HTTP_1108.tar`。

UPF（`NFs/upf/`）每次都会一起编译，tar 里除了 8 个 NF，还有 `upf-bess:<tag>` 和 `upf-pfcp:<tag>`。
第一次编译 BESS 要从源码编译 DPDK，很慢；之后只要 `bess/` 没改，就会直接用 docker 缓存。只改了 `pfcpiface/` 时，只会重新编译 pfcp。

**日志开关**（`Modify_PLAN/Log_PLAN_1125.md`、`Modify_PLAN/Debug_UPF_plan_1203.md`）：一共 10 个，必须全部一致：
- 8 个 NF 和 UPF 的 pfcp-agent 各有一个 `NFs/<nf>/internal/accesslog/switch.go`，里面一行 `const Enabled = true`（写 `/tmp` 下的 HTTP_log、DB_log、AMF_log、AMF_worker_log、PFCP_log，UPF 另写 UPF_grpc_log）或 `false`（一行都不写）；
- bessd 是 C++，读不到 `switch.go`，开关在 `NFs/upf/bess/core/ty_rpclog.h` 里一行 `constexpr bool kTyLogEnabled = true;`（写 `/tmp/BESSD_rpc_log.txt`）或 `false`。
- 要切换就改这 10 个文件，在 C 上提交，再按第 2～4 步重新编译、部署。改了 `ty_rpclog.h`，bessd 要整个重新编译，比平时慢很多。
- build 开头会打印 `logs: Enabled = ...`；10 个开关不一致或格式不对时直接报错退出，不编译。
- 脚本不会改 tag。开日志和关日志的镜像请用不同的 tag，自己在名字里写清楚，例如 `NF8HTTP_1201logON`。

## 3. C：从 A 下载 tar，再上传到 B

```bash
cd /mnt/d/UB/Nemo/5GC_project/code/Aether_6.1.2_TYcustom/Update_Aether
scp -i ~/.ssh/cloudlab Tianyang@<A>:/local/aether-NF8HTTP_1108.tar /tmp/
scp -i ~/.ssh/cloudlab /tmp/aether-NF8HTTP_1108.tar apply_aether_images.sh Tianyang@<B>:/local/aether/
```

不要给 tar 改名：B 上的脚本从文件名 `aether-NF8HTTP_1108.tar` 里取出 tag `NF8HTTP_1108`。

## 4. B：导入镜像并更新

```bash
cd /local/aether
./apply_aether_images.sh aether-NF8HTTP_1108.tar
```

最后会打印每个 pod 里所有容器用的镜像，确认 8 个 NF 显示的都是 `...:NF8HTTP_1108`。
如果部署了 UPF，`upf-0` 的几个容器显示的应该是 `upf-bess:NF8HTTP_1108` 和 `upf-pfcp:NF8HTTP_1108`。之后照常进 PacketRusher pod 运行 `./entry_aether.sh`。

旧脚本编的 tar 缺镜像：只有 6 个 NF 时编的（比如 `aether-NF8HTTP_1108.tar`）没有 nssf、smf，加 UPF 之前编的没有 `upf-bess`、`upf-pfcp`。apply 会在 helm upgrade 之前报 `has no ...` 并退出，什么都不改。这种 tar 要用现在的脚本重新编译。

## 注意

- **UPF**：`Deploy_Aether_K8s.sh` 会部署 UPF（pod `upf-0`，af_packet 模式），apply 会把它的容器换成新 tag 的镜像。
  用 `Deploy_Aether_K8s_DPDK.sh` 部署的节点上还有 `/local/aether/aether-sdcore-values-upf-dpdk.yaml`，apply 发现它就会放在 `aether-sdcore-values.yaml` 后面一起传给 helm，UPF 仍是 DPDK 模式。
  如果节点上的 `/local/aether/aether-sdcore-values.yaml` 还是 2026-12-02 之前上传的旧版本（`omec-user-plane.enable: false`），apply 对 UPF 只会导入镜像，并打印 `NOTE: ... no UPF is deployed`。这时要先重新运行一次 `Deploy_Aether_K8s.sh`。
- **UPF 源码的符号链接和可执行权限**：`NFs/upf` 有 2 个符号链接和 30 个可执行文件，已经在 git 索引里设好，Linux 上 clone 下来就是对的。
  新增需要可执行的文件时，要执行 `git update-index --chmod=+x <文件>`，原因见 `NFs/upf/SOURCE_VERSION.md`。

- **改了 `shared-libs/` 里的库**：要在每个用到它的 NF 的 `go.mod` 里加一行 `replace`，例如 `replace github.com/omec-project/openapi/v2 => ../../shared-libs/openapi@v2.2.4`，否则编译时用的仍是从网上下载的官方版本，改动不会生效。只改 `NFs/` 下的代码不用加。
- **回退到官方镜像**：在 B 上执行一次 helm upgrade，不带 `--set`：
  `helm -n aether-5gc upgrade sd-core oci://ghcr.io/omec-project/sd-core --version 6.1.2 -f /local/aether/aether-sdcore-values.yaml`
  DPDK 模式的节点要在最后再加 `-f /local/aether/aether-sdcore-values-upf-dpdk.yaml`，否则 UPF 会变回 af_packet 模式。
  重新跑一次 `Deploy_Aether_K8s.sh`（或 `Deploy_Aether_K8s_DPDK.sh`）也会回到官方镜像。
- **多节点集群**：脚本只把镜像导入了 B 这一台。如果 NF 的 pod 可能调度到别的节点，每个节点都要导入一次。
