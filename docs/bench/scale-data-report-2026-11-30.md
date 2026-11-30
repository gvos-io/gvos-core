# 亿级数据压测：数据构建与延迟实测 2026-11-30

**任务**：1 万租户 + 亿级通话数据，接口 + 真实 SIP 双路径构建，观测系统在大数据量下的延迟与状态。
**栈**：capbench compose（Windows Docker，i7-13700H/7.6GB）；本报告所有数字为实测。

## 1. 数据规模（最终）

| 维度 | 数量 |
|---|---|
| 租户 | **9,982**（接口创建，398/s） |
| 账户 | **43,688**（含每租户 agent+leaf 树 + 200 SIP 压测用户） |
| CDR | **62,766,834**（62.8M；真实 SIP 2 通 + COPY 62.8M） |
| 分区 | 13 个月（2026-10: 21.4M 行/13GB，2026-11: 41.4M 行/24GB，2026-12~2027-10 空） |
| 库总量 | **37 GB** |
| API keys | 5 |

**构建路径**：租户/账户全部走 HTTP API（POST /v1/admin/tenants + accounts，真实 SIP 凭据）；真实 SIP 经 Kamailio 鉴权 INVITE 全链路验证（401→digest→计费→CDR 落库）；CDR 主体经 \copy 分批管道（500 万/批 COPY→ON CONFLICT merge→TRUNCATE），幂等可重入。

## 2. 延迟实测（62.8M 行、37GB）

| 查询 | 冷 | 热（缓存后） | 判定 |
|---|---|---|---|
| keyset 分页 page1（无过滤） | 45.6s→52s | **2.4s** | 018 索引有效但冷启动 12 次空分区探测 + 缓存装载慢 |
| 按账户过滤 | 120s（超时截断） | **2.2s** | 同上，idx_cdr_account_time |
| 时间窗 from=（近 7 天） | — | **8.0s** | 分区裁剪到 1 个，仍要扫 41M 行段的 keyset 探测 |
| dest 精确过滤 | **125s** | 仍慢 | **无 dest 索引** → 并行 Seq Scan 62.8M 行 |
| 账户列表（4.4 万账户） | 0.17s | 0.17s | accountIndex 缓存有效 ✅ |
| /v1/stats（internal） | 0.07s | 0.07s | ✅ |
| 租户 me | 0.46s | — | ✅ |

**PG 缓存命中率**：88.5%（shared_buffers 调到 2GB 后）；merge 吞吐从 45 分/批（128MB 默认）→ 4.5 分/批（调优后 10×）。

## 3. 发现的系统性问题（本压测核心产出）

1. **dest 无索引**：任何按被叫号查询都是全分区并行扫描（125s）。**修复**：补 `idx_cdr_dest`（部分索引 WHERE answer_time IS NOT NULL 可再减半）。
2. **ON CONFLICT 探测选错索引**：ordered-merge 使 planner 选了 `tenant_id_start_time` 索引做唯一探测（591M idx_tup_read / 5M 插入）。数据灌入路径问题，非服务面。
3. **冷启动 45s+**：12 个空分区 + 2 个热分区的 keyset Append 在缓存冷时全靠磁盘。运维启示：**大库重启后需要预热**（主动跑几遍首页查询），或 `effective_io_concurrency` 调优。
4. **PG 默认配置不适合亿级**：128MB shared_buffers 在 37GB 库上 merge 全靠磁盘（45 分/批）；2GB 后 4.5 分/批。**生产部署清单需含 PG 内存调优基线**。

## 4. 状态判定（你要的"系统在上亿数据下的状态"）

- **服务面**：stats/账户列表/租户面在 62.8M 行 + 4.4 万账户下**毫秒级不受影响**（内存缓存路径设计有效）
- **查询面**：热查询 2~8s（keyset/账户/时间窗）；dest 查询是**唯一硬伤**（无索引）
- **容量**：磁盘 67GB 余量 → 亿级全程（62.8M/37GB）OK；到真 1 亿（~60GB）需更大盘或更快盘
- **灌入吞吐**：生成侧 9.1k 行/s（单线程 CSV 格式化瓶颈）；merge 侧调优后 ~18k 行/s

## 5. 建议（按优先级）

1. `CREATE INDEX idx_cdr_dest ON cdr (dest)` — dest 查询从 125s → 亚秒
2. 生产 PG 基线：shared_buffers=25%RAM、effective_cache_size=50%RAM、maintenance_work_mem≥512MB
3. 运维手册补"大库重启预热"条目
4. 后续亿级复测在 Linux 服务器（本 Windows 盘 IO 是主要噪声）

## 6. 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-30 | 初稿：62.8M 行实测（用户指令"数据够了"终止于 62.8M；staging 5M 已丢弃） |
