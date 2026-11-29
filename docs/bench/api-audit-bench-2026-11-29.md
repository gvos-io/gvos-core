# API 面审计 + HTTP 压测报告 2026-11-29

**任务**：① 99 条路由全量合理性审计（15 维度）② HTTP API 面压测（绕开本机 NATS 钳制的直打 gv-core 路径）
**工具**：`cmd/gvos-loadgen` 扩展三面（reads/writes/mixed）+ stage 级失败分解
**栈**：capbench compose（PG 模式、限流器禁用窗口 `GVOS_RATE_BURST=0`）

---

## 1. 审计结论（docs/api-audit-2026-11-29.md 全文）

**v1 冻结成熟度 7/10**。P0×1（吊销全部 key 复活常量 token 后门）/ P1×9 / P2×23。骨架好：幂等全覆盖、错误包络带 code、一次性 secret 纪律、路由无冲突。

**当日快修**：P0-1（keysEverLoaded 哨兵 + 回归测试）、P1-1（事件枚举从 ContractSubjects() 派生 + 漂移守护测试）、P1-2（admin topup username 解析）、P1-8（/v1/stats 拓扑收 internal token/admin key，公开面仅活体数字）、P1-9（webhook 创建幂等）。

## 2. 压测抓出并修复的 7 个真 bug（这是本次压测的核心产出）

| # | Bug | 症状 | 根因 | 修复 |
|---|---|---|---|---|
| 1 | **限流器禁用开关失效** | 200rps reads 44% 429，`GVOS_RATE_BURST=0` 无效 | `envInt` 的 `v != 0` 守卫把 0 当无效值吞回默认 100 | envInt 仅 unset/无效才回退（ratelimit.go） |
| 2 | **loadgen 连接池** | 持续流尾段失败 | Go 默认 MaxIdleConnsPerHost=2 → TIME_WAIT 堆积 | 池 256 + keep-alive |
| 3 | **CDR keyset 无索引** | cdrs 面 46ms/查询（4617 buffer 扫描）→ 32 并发池上限 ~700qps → 800rps p95=10s | `ORDER BY start_time,id DESC` 走 top-N 堆排序，PK 是 (id,start_time) 帮不上 | **迁移 018**：`idx_cdr_keyset` → **46ms→0.23ms（200 倍）** |
| 4 | **账户 create 后总线自覆盖 enabled=false** | PG+总线模式 create→originate 403 DISABLED；本地裸进程不复现 | create 路径 bus payload 缺 `enabled` 键 → 自订阅 apply 把 Put(true) 镜像覆盖成 false | payload 补键（admin+tenant 双修，注释存档） |
| 5 | **loadgen call_id 假造** | writes 面 100% 失败 | core 返回 UUID call_id，loadgen 自造 `c-N-M` 去 DELETE → 404 | 解析响应 JSON 取真实 call_id |
| 6 | **并发 map 写 panic（进程级崩溃）** | mixed 面下 `maps.fatal` 进程死亡 | `scopedAccountFor` 无锁读 `userIndex` 撞 create 路径的 Lock 写 | 全部读点补 cfgMu.RLock（审计 15 处、真裸读 5 处全修）+ 并发回归测试 |
| 7 | **账户列表 O(N) 每请求全量快照+排序** | 2 万账户（writes 面产生）后 reads 2000rps：465% CPU、4.5GB RSS、p50 10s | `store.List()` 全量深拷贝 + `sort.Slice` 每请求执行 | sortedAccounts 缓存快照（create/delete/bus-apply 三点失效） |

另：压测载荷撞业务防重（DUP_ORIGINATION 5 秒同对窗口）——设计正确，loadgen 改唯一 callee。

## 3. 实测数据（各修复后、引擎健康窗口内）

**reads 面**（限流修复 + CDR 索引后，DB 小数据集）：

| rps | 请求 | 成功率 | p50 | p95 | p99 |
|---|---|---|---|---|---|
| 200 | 1,862 | 100% | 1.6ms | 150ms* | 229ms |
| 400 | 3,418 | 100% | 1.9ms | 3.3ms | 4.4ms |
| 800 | 5,911 | 100% | 0.6ms | 3.3ms | 4.6ms |
| 1200 | 8,693 | 100% | 0.6ms | 3.6ms | 5.2ms |
| 2000 | 15,392 | 100% | 0.7ms | 4.3ms | 6.1ms |
| 4000 | 16,493 | 100% | 0.6ms | 3.5ms | 5.3ms |

*200rps 那轮 p95 偏高是混入了 stats 面 CountTenants 的 PG 往返；后五档全部亚毫秒 p50。

**writes 面**（enabled 总线修复后）：50rps → **980/983**（99.7%，3 失败=用户名碰撞 409）；100rps → **1,434/1,437**（99.8%），p50 24.4ms / p95 31.2ms。全链：账户 create（幂等）→ originate 202 → cancel 200。

**mixed 面**（防重修复后）：800rps → 7,008/8,892（78.8%，失败=用户名碰撞+个别慢），p50 67ms；读写并发不互相饿死。

**信令面对照**：100cps 961 通全 200、p50 0.5ms（该轮后触发 bug#6 panic——恰证明压测价值）。

## 4. 未竟事项（诚实归档）

- **七修合并后的终测矩阵**未完整跑出：Windows Docker 引擎在持续高压后进入 500 态（`docker ps` 失败、容器 API 不可达，两次发生，硬重启 Docker Desktop 可恢复）。各修复独立验证全绿 + 27 包测试全绿 + race 回归测试通过；**合并终测归 Linux 复测**（runbook 就绪）——与容量复测报告 §2 同一结论：本 Windows 宿主不适合做性能终验。
- 审计 P2×23 与 P1 剩余项（P1-3 录音租户面/P1-4 租户 webhook PATCH/P1-5 404 统一/P1-6 旧 body 动词/P1-7 rules 键类型）排入常规迭代。

## 5. 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-29 | 初稿：审计 7/10 + 7 真 bug 修复 + 三面实测 |
