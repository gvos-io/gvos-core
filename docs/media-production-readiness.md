# 媒体面生产就绪清单（media production readiness）

**日期**：2026-11-28
**定位**：把「媒体面生产化」从一句口号拆成可勾选的工程清单。B 线功能基线已三绿（SRTP / 转码 / 录音 spool，2026-11-26 首过 + 2026-11-28 在 17 个新提交的栈上复测零回归）；本文件列出从「spike 功能可用」到「生产可托管」之间的全部已知缺口、各自的前置条件与判定。

## 1. 现状（什么已经是对的）

| 项 | 状态 | 证据 |
|---|---|---|
| SRTP 双向加密 | ✅ e2e PASS | `test/srtp/run-pjsua-srtp.sh`（pjsua SRTP-mandatory → rtpengine `SRTP status: Active`） |
| 转码 | ✅ G722↔PCMU PASS | `test/srtp/run-pjsua-transcode.sh`（egress PCMU 策略 + answer 恢复 offerer 编码） |
| 录音 spool | ✅ pcap 落池 | `--recording-method pcap`（userspace 边界内）；50,818 文件实测 |
| 媒体路径静默关闭坑 | ✅ 已修 | entrypoint 空 env unset（handoff B 线根因 1） |
| offer/answer 路由 | ✅ 已修 | branch_route[RTP_OFFER] + onreply（handoff B 线根因 2） |

## 2. 生产缺口清单（按部署形态）

### 2.1 内核态（推荐生产形态：Linux 宿主 + xt_RTPENGINE）

| # | 缺口 | 前置 | 判定 |
|---|---|---|---|
| K1 | `xt_RTPENGINE` 内核模块加载 | Linux 宿主（本 Windows Docker 不可用） | `modprobe xt_RTPENGINE`；rtpengine `--table=0` 启动无 "kernel table not open" |
| K2 | recording-daemon MP3 输出 | K1（daemon 读 `/proc/rtpengine`） | `--profile recording` 出 .mp3 而非仅 pcap |
| K3 | 内核态转发性能基准 | K1 | 媒体吞吐 ≥ 昆石对标口径（1 万线带媒体/单机）；`GVOS_RTPENGINE_PORT_MAX` 按需扩 |

### 2.2 用户态（当前 compose 形态可先行的）

| # | 缺口 | 说明 | 判定 |
|---|---|---|---|
| U1 | 带真实双向媒体的容量压测 | 11-26 阶梯是信令+计费口径（SIPp 不收流）；媒体满载需 4 端口/通 | 30k 端口池 × 真实 RTP = 7,500 通上限实测；报告进 bench/ |
| U2 | Opus 转码 | mr26 转码器集无 Opus/ILBC；pjsua 侧需 libopus 重建 | e2e 脚本扩 Opus 用例 |
| U3 | 录音文件生命周期闭环 | pcap spool 已有；删除/retention API 已交付（A2），daemon MP3 后接 recpipe | 60 天录音从生成到清理全链 |
| ~~U4~~ ✅ 2026-11-30 | 媒体流可观测面板 | `gvos_media_streams` 仪表 + Grafana「AI media streams」；`/v1/admin/media/stats` 仍在 | 面板读活跃流数 |
| ~~U5 DTLS-SRTP~~ ✅ 已交付（2026-11-28） | GVOS_SRTP_DTLS=1 开关：Kamailio offer 渲染 DTLS=passive（默认 SDES 兼容保留）；pjsua --srtp-keying=1 指纹 offer 经 rtpengine --dtls-passive 终结 | test/srtp/run-pjsua-dtls.sh 双模式全 PASS（rtpengine netns 抓包证据链：230B SRTP 加密媒体 + 网关腿镜像） |

### 2.3 横切（两种形态都要）

| # | 缺口 | 说明 |
|---|---|---|
| X1 | rtpengine 多实例负载分担 | 当前 ×1；生产 N×M——锚定策略（dispatcher by call-id hash）与 Kamailio rtpengine 选点已支持多实例列表，缺容量验证 |
| ~~X2 媒体面 SLO 告警~~ ✅ 2026-11-30 | `gvos_media_rtt_over_budget_total` + 告警 `GvosMediaRTTOverBudget`（5 分钟内有超预算回声则 warning） |
| ~~X3 端口池耗尽~~ ✅ 行为已定 2026-11-30 | 同步路径 `rtpengine_offer` 失败 → `503 Media Unavailable` 并 exit；branch_route 失败 → `drop` 该分支，不再把没有媒体的 offer 转出去。演练本身仍要在 Linux 活栈上打满端口池确认一次 |

## 3. 排期建议

1. **U1（真实媒体容量）**——挡「媒体口径 2 万线」的项，要在 Linux 上带真实双向 RTP 复测
2. **K1/K2/K3**——随 Linux 生产宿主到位（本机 Windows Docker 加载不了 `xt_RTPENGINE`）
3. **U2/U3/X1**——Opus、录音 MP3 生命周期、多 rtpengine 分担，随规模
4. **X3 打满端口池的现场演练**——拒绝行为已写进 kamailio.cfg，活栈演练随 U1 一起做

## 4. 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-28 | 初稿：B 线三基线复测零回归 + 生产缺口清单化（交付 handoff 遗留 #7 的正式口径） |
| 2026-11-30 | U4/X2 可观测落地；X3 端口耗尽改为拒绝呼叫（503 / drop branch） |
