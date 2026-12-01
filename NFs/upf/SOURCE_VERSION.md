# Aether UPF 源码版本

此目录 `NFs/upf/` 与其他 NF 一样，使用官方 release tag 的源码快照，不包含 `.git`。
（2026-11-24 下载时放在仓库根目录 `Aether_UPF/`，2026-11-25 移到这里。）

- 上游仓库：https://github.com/omec-project/upf
- Release tag：`v2.6.3`
- Commit：`cd1fedb0ebbc50b2476c5b7c1a18adf2b85f9308`
- 源码内 `VERSION`：`2.6.3`
- 下载日期：2026-11-24
- 下载地址：https://codeload.github.com/omec-project/upf/tar.gz/cd1fedb0ebbc50b2476c5b7c1a18adf2b85f9308
- 源码包 SHA-256：`d15a56d34cf5d1deb01e63fc7e698f42c2afc2f1bde7a1b6f193b732d719da2f`

## 与部署配置的对应关系

`../../../cloudlab/K8s/Deploy_Aether/Deploy_Aether_K8s.sh` 固定使用 SD-Core Chart `6.1.2`。
`../../sdcore-helm-charts/bess-upf/values.yaml` 中对应的 UPF 镜像为：

```text
ghcr.io/omec-project/upf-bess:rel-2.6.3
ghcr.io/omec-project/upf-pfcp:rel-2.6.3
```

两个镜像对应同一个 `omec-project/upf` 仓库的 `v2.6.3` 源码：

- `pfcpiface/`：PFCP Agent，处理 SMF 发来的 PFCP 消息并配置数据面。
- `bess/`：BESS 数据面源码，包含实际的报文处理实现。
- `cmd/`：程序入口。
- `conf/`、`docs/`：配置示例与文档。

已额外下载并检查部署脚本实际引用的官方 OCI 发布包 `ghcr.io/omec-project/sd-core:6.1.2`，
不只依赖本地 Chart 副本。发布包的 `sd-core/Chart.yaml` 确认版本为 `6.1.2`，其
`sd-core/charts/bess-upf/values.yaml` 同样指定上述两个 `rel-2.6.3` 镜像。

- Chart manifest digest：`sha256:67e282d2c76b09ebb1bc4a938ec07b07e9f9723789f0487f2db25d4dd8d9969e`
- Chart 内容包 digest：`sha256:4125183f8d23f100e271f3f9c0801ed0cb5ffe953c00b684aa0a7dfd7c588398`
- 官方 Chart 源码 tag：`v6.1.2`，commit `69687872f1c00c88e25a3b3125e14110e481e12b`
- 官方源码对照：https://github.com/omec-project/sdcore-helm-charts/blob/v6.1.2/bess-upf/values.yaml

当前 `../../../cloudlab/K8s/Deploy_Aether/aether-sdcore-values.yaml` 设置 `omec-user-plane.enable: false`。
本次仅补充配套版本源码，没有启用 UPF 或修改部署配置。

## 下载校验与 Windows 符号链接

已将解压后的 675 个普通文件逐个与源码包中的原始内容进行字节比较，并核对 `VERSION` 为 `2.6.3`。
本次未执行编译或运行测试。

源码包含两个符号链接和 30 个带可执行权限的文件（如 `bess/build.py`、`conf/*.py`）。
Windows 工作区里这两个链接是写着目标路径的文本文件：

| 路径 | 链接目标 |
|---|---|
| `bess/bin/bessctl` | `../bessctl/bessctl` |
| `bess/bin/bessd` | `../core/bessd` |

2026-11-25 提交到 git 时，已按上游源码包在 git 索引里设好文件模式：两个链接是 120000（符号链接），
30 个文件是 100755，其余 100644。所以在 Linux 上 `git clone` / `git pull` 得到的就是真的符号链接和可执行文件，
不用手动恢复。仓库 `core.symlinks=false`、`core.filemode=false`，以后在 Windows / WSL 里
`git add` 会保留索引里已有的模式。新增需要可执行的文件时，要执行 `git update-index --chmod=+x <文件>`。

`Update_Aether/build_aether_images.sh` 在编译前会检查 `bess/bin/bessd` 是否为符号链接、`bess/build.py` 是否可执行。
