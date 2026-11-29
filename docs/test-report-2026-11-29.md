# 测试报告 2026-11-29（三层全量）

**触发**：用户要求「帮我进行测试」——在 99/99 路由覆盖套件（2b4286c）基础上执行完整测试闭环。

## 测试金字塔

### L1 · 内存模式全量（`go test ./internal/... ./sdk/`）
**28/28 包全绿**，含：
- 路由覆盖六套件（99/99 路由直接 HTTP 调用）
- 行为套件（98 函数/5210 行：划拨守恒、409 语义、越权 404、状态机、确认流、鉴权矩阵）
- SIP UAC 回环（包级 mock UDP）、MCP（握手/工具/确认流/stdio）、SDK 生命周期

**抓出第 9 个 bug**：`sipuac.NewClient` 把 `LocalPort:0`（调用方"用默认 5070"）当固定端口绑定——并行测试包跑时 5070 碰撞（约 40% 组合运行必现 `bind: Only one usage`）。修复：0 = 内核分配端口（Via/Contact 宣告真实端口）。修复后 6 连跑零失败。

### L2 · PG 门控套件（`GVOS_TEST_DSN` → throwaway PG 16 + 18 迁移）
**api 包连续 3 轮全绿 + shared 5 包全绿**：持久化三件套（keys/AXB/幂等）、重启恢复、跨重启幂等回放、多组计费、租户 CRUD、生命周期、CDR keyset。

**抓出第 10 个 bug**：`TestResetRuntimeState` 的 fixture 清单不全（缺 pggrp/wdiag 等 8 个前缀 + rate_groups 残留）——第二轮起 DUPLICATE 碰撞。修复：清理清单补全 + ledger 先删。

### L3 · 活栈端到端（capbench 全栈，真实 HTTP）
**58/58 全平面 PASS**：
- 公开 3（healthz/stats 公开子集/openapi）+ 信令 3（start/answer/end 全链）
- 客户发起 4（POST 202/列表/单条/终态 409）
- admin 读 30（账户 6 面、审计、CDR、网关、熔断、费率组、key、webhook、retry-policy、AXB、黑白名单、ipallow、注册、DID、套餐、录音、媒体、设置、报表、风控、租户）
- admin 写 7（quote/preview/topup/keys/AXB/blocklist/webhook）
- 租户面 6 + 负面 4（无 key 401、跨租户 403、无幂等 409）
- MCP 6 套件 + SDK 生命周期套件全绿

3 个测试侧 fixture 修正（网关 UUID、view 参数、kind 必填、201 语义）——均为脚本错而非服务错。

## 本轮修复的两个真 bug（第 9/第 10 个，均测试发现）

| # | bug | 症状 | 修复 |
|---|---|---|---|
| 9 | sipuac 固定端口默认 | 并行包测试 40% 率 bind 失败 | 0=内核分配 |
| 10 | 测试 fixture 清理不全 | PG 门控第二轮 DUPLICATE | 清单补全+FK 顺序 |

## 复现命令

```bash
cd gvos-core
go test ./internal/... ./sdk/                                    # L1
docker run -d --name pg -e POSTGRES_PASSWORD=pgtest -e POSTGRES_USER=gvos -e POSTGRES_DB=gvos -p 55432:5432 postgres:16-alpine
# 灌 migrations/0*.sql 后：
GVOS_TEST_DSN="postgres://gvos:pgtest@127.0.0.1:55432/gvos" go test ./internal/api/  # L2
# L3: 活栈 + scripts（报告内嵌清单）
```
