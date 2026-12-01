# gvos 运维手册

**适用**：gvos v0.3+（compose 单机 / compose-ha 双机）
**读者**：系统运维工程师、交付实施工程师

---

## 0. 生产前必须完成的加固

- **更换全部演示凭据**：本地 compose 从 `deploy/.env.example` 复制为
  `deploy/.env`（已 gitignore）后改掉 admin token / PG / NATS / RustFS /
  Grafana 口令；k8s 按 `deploy/k8s/secrets.example.yaml` 创建
  `gvos-secrets` 与 `nats-auth`，**清单内不再写明文口令**。NATS 总线承载
  呼叫控制（bill-lock RPC、结束事件、配置广播），无凭据连接被拒
- **金额口径（历史数据）**：2026-11 修复前写入的 CDR/账本金额放大了一万倍
  （定点整数被直接写入 NUMERIC）。修复只影响新写入；旧库对账前先核对量级
  （cost 500 ≈ 0.05 元），异常库按 ÷10^4 修正或重建
- **CDR 分区**：启动与每小时报表任务会自动确保当月与未来 3 个月的月分区，
  无需手工 cron（`migrations/006` 保留为参考）
- **Redis 持久化**：compose 形态已开 AOF everysec；自管 Redis 请保持 AOF 开启
  （余额权威无持久化 = 重启后按小时快照回滚）
- **PostgreSQL 内存基线**（话单达到千万行以上时默认 128MB `shared_buffers`
  会把合并和首页查询打到磁盘上。2026-11-30 在 6,280 万行 / 37GB 上实测：
  128MB 时每批合并约 45 分钟，调到 2GB 后约 4.5 分钟）：
  - `shared_buffers` = 物理内存的 25%（本机压测盘 7.6GB 时用 2GB）
  - `effective_cache_size` = 物理内存的 50%
  - `maintenance_work_mem` ≥ 512MB（建索引、`VACUUM`、批量合并）
  - `effective_io_concurrency` 按盘类型调（SSD 200 起）
- **大库重启后预热**：冷缓存时 keyset 首页会扫空分区，6,280 万行上实测约 45 秒。
  重启 PostgreSQL 或 gv-core 之后、把流量切回来之前，用管理面 key 把首页和
  近 7 天各打两遍，确认热查询回到数秒内再放量：

```bash
# 替换 $KEY。两次都要打：第一次装缓存，第二次才是热延迟。
for i in 1 2; do
  curl -s -o /dev/null -w "cdr page1 try $i %{time_total}s\n" \
    -H "Authorization: Bearer $KEY" \
    "http://127.0.0.1:28080/v1/admin/cdrs?limit=50"
  curl -s -o /dev/null -w "cdr 7d try $i %{time_total}s\n" \
    -H "Authorization: Bearer $KEY" \
    "http://127.0.0.1:28080/v1/admin/cdrs?limit=50&from=2026-11-23"
done
```

## 1. 日常运维

### 1.1 健康检查（每日）

```bash
# 组件健康
docker compose -f deploy/docker-compose.yml -p gvos ps
curl -s http://127.0.0.1:28080/healthz        # 应返回 ok

# 计账一致性（核心 invariant，任何时刻 CDR 与账本必须对平）
docker exec gvos-postgres-1 psql -U gvos -t -c "
SELECT 'cdr', count(*), round(sum(cost)::numeric,7) FROM cdr
UNION ALL
SELECT 'ledger', count(*), round(-sum(delta)::numeric,7) FROM balance_ledger
WHERE reason='call-settle';"
# 两行金额必须相等；不等 → 立即停写并联系研发

# 僵尸通话（live_calls 持续 >0 超过 11 分钟为异常）
curl -s http://127.0.0.1:28080/v1/stats
```

### 1.2 关键日志

```bash
docker logs gvos-gv-core-1   # 计费控制面：TEARDOWN/MEDIA/REPORT/RISK-ALERT
docker logs gvos-kamailio-1  # 信令面：bill-lock/dispatching/in-dialog
docker logs gvos-rtpengine-1 # 媒体面
```

告警关键词：`RISK-ALERT`（风控命中）、`TEARDOWN`（强制拆线）、
`cdr event failed`（Kamailio→gv-core 链路异常）、`bill-lock REJECTED`
（余额/风控拒绝——量大时检查客户余额或规则）。

## 2. 备份与恢复

### 2.1 备份（每日）

```bash
# 逻辑备份（全部业务数据：账务/费率/审计/CDR）
docker exec gvos-postgres-1 pg_dump -U gvos -Fc gvos \
  > backup/gvos-$(date +%F).dump

# 录音 spool（pcap / 转码中间产物）
docker run --rm -v gvos_recdata:/data -v $PWD/backup:/b alpine \
  tar czf /b/recording-$(date +%F).tgz -C /data .

# RustFS 对象卷（`--profile recording`；S3 归档本尊）
docker run --rm -v deploy_rustfs-data:/data -v $PWD/backup:/b alpine \
  tar czf /b/rustfs-$(date +%F).tgz -C /data .
```

录音对象存储（RustFS）冒烟：

```bash
docker compose -f deploy/docker-compose.yml --profile recording up -d rustfs
go run ./deploy/verify-rustfs   # Put / PresignGet / Delete
```

凭据见 `deploy/.env` 的 `RUSTFS_*` 与 `GVOS_RECORDING_S3_*`（S3 API
`:29000`，控制台 `:29001`）。

### 2.2 恢复

```bash
docker exec -i gvos-postgres-1 pg_restore -U gvos -d gvos --clean backup/gvos-YYYY-MM-DD.dump
# 录音卷：解包回 recdata 卷
```

**验证恢复**：恢复后必跑 §1.1 的计账一致性查询；CDR 总数与金额应与
备份时刻一致。**恢复演练每季度至少一次**（在隔离环境做，不动生产）。

### 2.3 compose-ha 双机

复制链由 PostgreSQL 流复制承担，standby 实时同步。主库故障：
`docker exec gvosha-pg-standby-1 pg_ctl promote -D /var/lib/postgresql/data`
（参考 `test/ha/drill.sh`——已验证 RTO 1s、RPO 334ms）。
**提升后原主库不可直接回切**（时间线分叉），需重新 basebackup。

## 3. 升级

```bash
# 0. 升级前：完整备份（§2.1）+ 记录当前镜像版本
# 1. 拉新代码/镜像
# 2. 滚动升级（计费面秒级中断窗口）
docker compose -p gvos up -d --build gv-core
# 3. 数据库迁移：按序执行 migrations/00N_*.sql
docker exec -i gvos-postgres-1 psql -U gvos < migrations/00N_xxx.sql
# 4. 冒烟：跑 test/security/baseline.sh + 一通 SIPp 认证呼叫
```

规则：**先起新版本容器再切流量**（无状态设计支持并行验证）；
数据库迁移脚本只增不改（新增列/表，永不改旧列语义）——回滚 =
旧镜像 + 数据不变。

## 4. 常见故障排查

| 现象 | 排查顺序 |
|---|---|
| 呼叫全部 403 | gv-core stats 余额 → 账户 credit；风控规则（`GET /v1/admin/risk-rules`）；黑名单 |
| 呼叫 503 No Gateway | `kamcmd htable.dump gw` 是否空表 → 看 `GW_POLL`/`GW_SYNC` 日志；空表多在 Kamailio 刚重启（≤5s 应自愈）；仍空则查 `curl -H "X-GVOS-Internal:…" gv-core:8080/v1/internal/gateway-snapshot` 与 demo-gw/网关可达性；`gwfail` 冷却见 `htable.dump gwfail` |
| bill-lock REJECTED rc=3 | Kamailio→gv-core 网络断（`docker ps` 看 gv-core 状态） |
| live_calls 持续增长 | UAS/网关不发 BYE；10 分钟后清扫器自动结算；持续增长=泄漏，报研发 |
| 大量 `REMOTE-SETTLE` | Call-ID 粘性失效或滚动发布过久；查 LB hash；偶发可接受，持续升高要修粘性 |
| REGISTER 失败 | accounts 表 ha1 是否为 CHAR(32)；version 表 accounts=7 |
| dispatcher 启动失败 | version 表 gateways/dispatcher=4；gateways 表列形状（flags/priority） |
| CDR 与账本不平 | 停写 → 导出两张表 → 联系研发（正常情况下不可能，WAL/事务保证） |

## 5. 安全加固清单（生产部署必做）

- [ ] 管理令牌换随机值（**不要用 dev-admin-token**）；启用 gv-core TLS（`-tls-cert/-tls-key`）
- [ ] PostgreSQL 强密码 + `sslmode=require`（内网可 `verify-ca`）
- [ ] 管理端口（8080）不对公网暴露——仅 VPN/内网/堡垒机
- [ ] SIP 端口暴露面最小化；启用 fail2ban 级别的来源限制
- [ ] 每季度跑 `test/security/baseline.sh` + 第三方渗透测试
- [ ] 审计日志异地归档（audit_log 表 append-only，禁止 UPDATE/DELETE 权限）
- [ ] Docker 密钥管理：生产不用 bind-mount 明文 key（用 k8s secret/docker secret）

## 6. 多副本 gv-core（粘性 + 远程结算）

计费热状态（Interim / teardown / 媒体流）仍驻留**本机 map**；多副本部署必须：

1. **LB 按 Call-ID 粘性（主路径）**  
   对 `gvos.svc.call.*` / HTTP `/v1/call/*` 用 Call-ID（或 From+Call-ID）做
   consistent hash / sticky session，保证同一通话的 Start/Interim/End 落到同一副本。
2. **Redis call meta 兜底（已实现）**  
   Start 写入 `gvos:callmeta:{callID}`（TTL 15m）；本机 End miss 时 peer 用 meta 做一次
   `remote-settle`（扣/退余额 + 清 admission）。`gvos:callsettled:{callID}` SETNX
   （**TTL 2m**，仅覆盖双 End 竞态）防止双结算。日志关键词：`REMOTE-SETTLE`。
3. **监控**  
   `REMOTE-SETTLE` 比例应接近 0；持续升高 = 粘性失效或滚动发布窗口过长。  
   可选：监控 `gvos:callsettled:*` 键数量（异常堆积说明 CPS×TTL 过大或锁未过期）。

计费扣款语义（Mode A）：**只扣主叫叶子账户**；上级代理保留并发/CPS 上限，
不与叶子同额预扣。上级分润若需要，走独立账本行，不共用 Reserve。

环境变量：

| 变量 | 默认 | 含义 |
|------|------|------|
| `GVOS_REDIS_URL` | （空=内存单副本） | 多副本必配；余额/准入/callmeta 权威 |
| `GVOS_RISK_MODE` | `open` | `strict`：Redis 风控不可用时拒呼 |
| `GVOS_PKG_MODE` | `list_price` | `open`：Redis 套餐不可用时回退本地免费分钟 |

边缘冷启动：Kamailio `GW_POLL` 每 5s 拉 `GET /v1/internal/gateway-snapshot`；
core 启动立即 `gvos.cfg.reload` 广播（不等 60s）。重启后空 `gw` htable 应在数秒内自愈。

## 7. 容量规划参考

- **实测基线**（见 `docs/bench/capacity-report-v0.md` v0.3）：单节点
  2,000 并发 / 100 CPS 聚合零失败，账目零漂移
- 扩容路径：信令节点无状态（加 Kamailio 容器 + LB）；媒体加
  rtpengine 节点；计费控制面可水平扩（**Call-ID 粘性 + Redis**，见 §6；
  架构压测见 `docs/bench/bench10-report-2026-11-22.md`）
- 数据增长：CDR 月分区自动路由；**每月建下月分区**（预留
  `migrations/006_partition_maintenance.sql` 手工执行或挂 cron）；
  超过保留期的分区 `DETACH + 归档到对象存储`
- 磁盘预算：CDR ≈ 1KB/通（含索引）；录音 ≈ 100KB/分钟（pcap）——
  按话务量预估，录音卷建议独立磁盘
## 8. 支持与升级通道

- 工单/邮件：support@gvos.example
- 安全漏洞：security@gvos.example（PGP 可用，72h 响应）
- 升级窗口建议：话务低谷期（本地时间 03:00-05:00），提前 24h 备份

## IP 白名单（源 IP 准入）

管理入口（Bearer admin token）：

```bash
# 全量替换规则（空表 = 默认拒绝所有 SIP 源）
curl -X POST -H "Authorization: Bearer <token>"   -d '{"rules":[{"id":"office","cidr":"203.0.113.0/24","action":"allow"},
                {"id":"quarantine","cidr":"203.0.113.66/32","action":"deny"}]}'   http://<gv-core>:8080/v1/admin/ipallow

# 查看当前规则
curl -H "Authorization: Bearer <token>" http://<gv-core>:8080/v1/admin/ipallow

# 删除单条
curl -X POST -H "Authorization: Bearer <token>"   -d '{"remove_id":"quarantine"}' http://<gv-core>:8080/v1/admin/ipallow

# 有意清空（全量拒绝）：必须显式确认，否则 409 CONFIRM_REQUIRED
curl -X POST -H "Authorization: Bearer <token>"   -d '{"rules":[],"confirm_empty":true}' http://<gv-core>:8080/v1/admin/ipallow
```

语义与传播路径：

- **默认拒绝**：未命中任何 allow 规则的源一律 403；deny 规则优先于 allow（例外语义）
- **清空守卫**：把非空规则集置空（`rules:[]`、删除最后一条、`remove_id` 删到空）需要
  `confirm_empty:true`，否则 409 拒绝——空集秒级广播到边缘，一次手滑就是全网 SIP 断话
- 变更即时广播到所有 gv-core 副本（`gvos.cfg.reload`）；Kamailio 信令节点每 30s 经
  `/v1/internal/ipallow-snapshot` 拉取版本化快照到内存 htable；快照未加载前 fail-open
  **有界**：进程启动后 `GVOS_IPALLOW_BOOT_GRACE`（默认 90s，3 个轮询周期）内放行等待同步，
  超时仍未同步则翻 fail-closed 并每 60s 打 L_ERR（查 `GVOS_INTERNAL_TOKEN` / `GVOS_CORE_HOST` / NATS）
- 规则持久化在 `settings` 表（`ip_allowlist` key），重启恢复
- Kamailio 侧需设置环境变量：`GVOS_CORE_HOST`（gv-core 地址）与 `GVOS_INTERNAL_TOKEN`
  （内部快照令牌，必须与 gv-core 一致；生产环境更换默认值）
- Digest HA1 认证走 authcache htable（24h TTL）——稳态下每通呼叫 0 次 PG 查询

## 时钟纪律（ADR-0004）

计费时间戳的权威是 **gv-core 进程时钟**（CDR 落库以 gv-core 收到事件时刻为准，Kamailio 侧载荷时间为辅）；PG 的 now() 仅作审计行时间。多副本部署的硬性前置：

- **所有 gv-core / Kamailio / PG 节点必须 NTP 同步，偏差预算 ±50ms**；
- 每次交付跑 `bash test/security/baseline.sh`（含 NTP 同步与 chrony 偏移检查项）；
- 跨副本对账报告含"时钟偏差抽检"一节；
- 套餐周期 key（cycleKey）与风控日费用窗口由 gv-core 统一生成，Kamailio 不生成周期边界 key。

## 9. API 路由总账（2026-11-28 对齐版）

> 2026-11-28 起本节取代旧版零散 curl 示例（旧 §1.1 等处的路径若与本
> 节冲突，以本节 + /openapi.json 为准）。

本节是运维视角的接口面总账：curl 例子 + 平面归属 + 关键行为。
契约的**唯一权威**是 `GET /openapi.json`（51 路径，spec→路由有 CI
回归测试守护）；本节是运维手册的人读版本。鉴权三平面：
`X-GVOS-Internal`（信令面 1-4，缺省 fail-closed）、
`Authorization: Bearer gvos_*` API key（admin/tenant/客户面）、
无鉴权（healthz/stats）。

### 9.1 信令事件面（内部 token，Kamailio → core）

| 路由 | 用途 |
|---|---|
| `POST /v1/call/start` | INVITE 计费预锁（403 DISABLED/FORBIDDEN/INSUFFICIENT_CREDIT、429 限额、503 权威不可用） |
| `POST /v1/call/answer` / `POST /v1/call/end` | 应答/结算 + CDR |
| `GET /v1/stats` | 全局快照 + counts |

### 9.2 客户发起面 `/v1/calls`（API key；M11 F1）

```bash
curl -X POST :28080/v1/calls \
  -H "Authorization: Bearer $KEY" -H "Idempotency-Key: $UNIQ" \
  -d '{"caller":"13800001234","callee":"13900005678","account_id":"1000"}'
# 202 {call_id, state:pending} — 状态经 GET /v1/calls/{id} 或 call.state webhook
curl -X DELETE :28080/v1/calls/$CALL_ID ...   # 取消/拆线
```
边缘侧由 `gvos-originate` 二进制消费 `gvos.call.originate` 拨号（
`GVOS_ORIG_SIP_ADDR` 指向 Kamailio trunk）。

### 9.3 admin 面速查（Bearer key；全部有审计）

**账户**：`GET/POST /v1/admin/accounts`（分页 limit/cursor）、
`GET/PATCH/DELETE /v1/admin/accounts/{id}`（PATCH 旋钮含 enabled、
DELETE 软删 409 有子账户；**credit 不可 PATCH**——余额只走
topup/结算/划拨）、`POST .../topup`、`GET .../ledger`（账本流水）、
`GET .../tree`（计费链）、`GET .../live`（并发 vs 限额）。

**租户/费率**：`GET/POST/PATCH/DELETE /v1/admin/tenants`（重名 409、
有账户 409）、`GET/PUT /v1/admin/rates?group=`（组参数，行带组名）、
`DELETE /v1/admin/rates/{prefix}?group=`、`GET/POST /v1/admin/rate-groups`
（demo 组受保护不可删）、`POST /v1/admin/rates/quote`（试算）。

**路由/熔断**：`GET/PUT /v1/admin/gateways`、`DELETE .../{id}`（落库不
复活）、`GET .../{id}/breaker`、`POST .../{id}/unlock`（M12 解锁）、
`GET/PUT /v1/admin/gateways-breaker/config`、`POST /v1/admin/routes/preview`。

**风控/策略**：`GET/PUT /v1/admin/risk-rules`（含 counters）、黑名单
`GET/POST/DELETE blocklist-entries`（三段式 `[black|white:]src|dest:pattern`）、
`PUT/DELETE /v1/admin/blocklist-sources`（feed 源管理，boot 覆盖 env）、
ipallow `GET/POST/DELETE`（清空需 confirm_empty）。

**运营数据**：`GET /v1/admin/cdrs`（PG 历史权威 + account_id/dest/call_id/
from/to 过滤 + keyset）、`GET /v1/admin/audit`（审计回溯）、
`GET /v1/admin/reports?day=|from=&to=`、`GET /v1/admin/settings`（只读巡检——
**没有通用写面**，写走各专属 API）、`GET /v1/admin/media/stats`。

**套餐/DID/AXB**：`GET/PUT /v1/admin/packages`（assign/unassign_account）、
DID `POST/GET/DELETE`（enabled 缺省 true）、AXB `POST/GET/DELETE bindings`
+ stats（PG 持久 + cfg.reload axb 广播）。

**webhook**：`POST/GET/PATCH/DELETE /v1/admin/webhooks`（PATCH 的 secret
不可变）、`GET .../deliveries`（游标）、`POST .../deliveries/{id}/replay`、
`GET/PUT /v1/admin/webhooks/retry-policy`。

**密钥**：`POST/GET/DELETE /v1/admin/keys`（key 明文只显一次；PG 持久 +
cfg.reload keys 副本收敛）。

### 9.4 tenant 自助面（Bearer key role=tenant|agent）

只读：`me/accounts/cdrs/stats/packages/usage` + WS `cdr-stream`（心跳/
pong/since 续传/丢帧 ctrl 帧）。写（role=tenant only）：`POST /v1/tenant/
accounts`（初始额度=从租户余额**划拨**）、`POST /v1/tenant/accounts/{id}/
topup`（正 delta 下行划拨）、`POST/GET/DELETE /v1/tenant/webhooks`。

### 9.5 webhook 事件封闭枚举（v1 信封）

`cdr.completed`、`call.teardown`、`account.low_balance`、`risk.blocked`、
`package.exhausted`、`call.state`。签名为 Stripe 风格 HMAC（重放窗口
5 分钟），订阅 URL 强制 https+公网。

### 9.6 运维要点速记

- 所有列表面统一 `items/next_cursor` 包络（console 兼容）
- 幂等键覆盖动钱路由（topup/allocate/packages/keys/calls）
- 保留策略：webhook_deliveries 7 天（GVOS_DELIVERY_TTL_DAYS）、录音
  GVOS_RECORDING_TTL_DAYS（0=永久）、幂等键 24h、AXB 死绑定 24h
- 内存 demo 模式对 audit/ledger/rate-groups/tenants 写面诚实回 503
