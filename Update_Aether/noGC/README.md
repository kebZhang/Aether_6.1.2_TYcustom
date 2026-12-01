# noGC：实验过程中所有 NF 都不做 GC

以下全部在 K8s 机器上运行。

## 1. 部署 forceGC 镜像

```bash
cd /local/Aether_6.1.2_TYcustom/Update_Aether
./apply_aether_images.sh aether-NF8HTTP_forGC_1109v2.tar
```

tar 要放在这个目录下。最后打印的表里，8 个 NF 的镜像都应该以 `:NF8HTTP_forGC_1109v2` 结尾。

## 2. 更新 noGC 和 maxprocs 的配置

```bash
cd /local/Aether_6.1.2_TYcustom/Update_Aether/noGC
./set_aether_noGC.sh aether-noGC_128_32.txt
```

GOMAXPROCS 按 txt 设（amf 128，其余 32）；txt 里列出的 NF 一律关 GC（`GOGC=off GOMEMLIMIT=32GiB GODEBUG=gctrace=1`）。8 个 NF 会重启。

必须在第 1 步之后运行。以后每次 apply（helm upgrade）都会把 amf、smf 的 GC 重新打开，apply 之后都要再运行一次这一步。

## 3. 检查 maxprocs 和 GC 的设置

```bash
for nf in nrf amf ausf nssf pcf smf udm udr; do echo -n "$nf  "; kubectl -n aether-5gc exec deploy/$nf -c $nf -- sh -c 'tr "\0" "\n" </proc/1/environ | grep -E "^(GOMAXPROCS|GOGC|GOMEMLIMIT|GODEBUG)=" | tr "\n" " "'; echo; done
```

每个 NF 一行，显示 NF 进程实际拿到的值（顺序不固定），应该是：

- 8 个 NF 都有 `GOGC=off GOMEMLIMIT=32GiB GODEBUG=gctrace=1`
- amf 是 `GOMAXPROCS=128`，其余是 `GOMAXPROCS=32`

## 4. 每次实验前，强制 GC

```bash
./force_gc_allNF.sh
```

最后一行是 `ALL GC DONE` 再开始实验。最后一行是 `GC NOT CONFIRMED` 时不要开始实验，原因写在 `FAILED` 的下一行。

最后一个实验结束后也运行一次，确认最后一个实验里没有发生 GC。

## 实验做完，恢复 GC

```bash
./set_aether_noGC.sh gc-on
```
