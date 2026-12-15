# ADR-0007:应用服务层 internal/appsvc——编排不寄居接口层

**状态**:已接受(2026-12-15)

## 背景

ADR-0005 把 `internal/api` 定为接口层、放在依赖顶点,但只约束了 api **能 import 谁**,没有约束 api **内部装什么**。结果是跨域编排直接寄居在 interface 层:`callStart`/`callAnswer`/`callEnd`/`finishCDR`/`observeBreaker`(呼叫生命周期,一个函数横跨 billingdomain 的 account/rate/billing/pkgplan、customerdomain 的 riskctrl/blocklist/did/axb/gateway、callcore、mediamain 四个上下文)和 `transferDown`/`liveBalance`(租户转账原语)全部住在 `internal/api` 的 Server 方法里,HTTP 面(Kamailio http_connect)与 NATS 面(gvos.svc.call.*、cdr.raw)复用同一入口。评审裁决:这是"该有一层而没有"——应用编排层缺位,接口层被迫同时承担投影和编排两个职责。

## 备选项

| 选项 | 评价 |
|---|---|
| ①维持现状,靠 api 内部文件划分约定 | ❌ 约定无强制力;编排已经和 Server 私有状态缠绕,继续生长只会更深 |
| ②按 BC 拆多个应用包(callapp/moneyapp/…) | ❌ 拆更碎:当前只有两簇编排,多包只添 import 噪音;ADR-0005 的 BC 目录语义属于域层,应用层按用例聚簇即可 |
| ③**单包 `internal/appsvc`(选定)** | 一个包、两个 Service(call.go / transfer.go / deps.go);将来某簇编排长大到需要独立演化时再拆 |

## 决定

1. **新建 `internal/appsvc` 应用服务层**,承接两簇编排:`CallService`(callStart → `Start`、callAnswer → `Answer`、answeredSeconds → `AnsweredSeconds`、callEnd → `End`、finishCDR → `FinishCDR`、observeBreaker → `ObserveBreaker`,及配套 `CallStartReq`/`CallEndReq`)与 `TransferService`(`TransferDown`/`LiveBalance`)。这是**搬移不是重写**:错误码、错误文案、日志、指标、事件 payload、锁顺序逐段原样。
2. **appsvc 不感知 HTTP/NATS**:不 import net/http、总线或 webhook 包;服务返回 `(code, payload)` 元组,双 face(HTTP handler 写状态码,NATS responder 装进 reply envelope)各自投影同一入口,两个传输面不可能分叉。错误契约类型 `ErrorEnvelope` 由 appsvc 定义,api 以类型别名沿用(同一类型,序列化与测试断言不变)。
3. **Server 私有状态不复制,以函数注入**:cfgMu 保护的 rateTables/userIndex 读取、装配后才赋值的运行时状态(events 总线、bal Redis 面、recordEnabled、asyncCdr)、以及 webhook/审计/origination/CDR 持久化等接口层分发,全部经 `CallHooks`/`TransferDeps.Bal` 闭包注入。闭包在 Server 侧执行原临界区——锁的获取顺序与范围与拆分前逐字节等价(cfgMu→store 的嵌套读也原样保留)。
4. **缠绕点不硬拆**:`storeCdr` 与内存 CDR ring(cdrs/cdrsMu)留在 api——ring 被 handleCDRList/statsBody/租户扫描在同一把锁下读取,搬走即重写这些读路径;appsvc 经 `StoreCDR` hook 写入,锁语义零变化。部分提取优于冒险提取。
5. **依赖规则(deprules 强制,进 `go test ./...` 门禁)**:`api` → `appsvc` ✅;`appsvc` → 域包/shared ✅;`appsvc` → `api` ❌。api 的 Server 在构造尾部装配 appsvc,原方法名保留为薄委托,HTTP/NATS 调用点零改动。

## 后果

- `callapi.go`/`tenant_write.go` 退化为薄委托 + HTTP 包装;api 的既有测试(经 handler 与 Server 委托端到端覆盖编排)原样通过,充当本次重构的安全网;appsvc 另有冒烟测试证明其能独立于 Server 站在域包上,并在包内自检 appsvc→api 边不存在。
- 呼叫生命周期三个指标序列(gvos_calls_started_total / gvos_calls_ended_total / gvos_callstart_seconds)随编排迁入 appsvc;注册表是进程级、按名索引,/metrics 输出不变。
- 后续拆解 Server god object(ADR-0005 第二步的遗留)时,编排逻辑不再随字段搬家:字段换位置只需改注入闭包,appsvc 与域包不动。
