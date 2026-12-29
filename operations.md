# 生产部署与运维口径

grape 单二进制（Go 后端 + 内嵌前端 SPA）的生产化部署与运维口径：多实例
粘性、SSE 超时治理、优雅停机、保留期与归档、密钥管理、框架升级检查单。
数据库部署见 [deploy_db.md](deploy_db.md)，权限模型见
[permission.md](permission.md)，复现取证见 [replay.md](replay.md)，本文不
重复。

## 构建与发布

```bash
# 1. 前端构建（产物进 web/dist，编译期被 go:embed 收录；顺序不可颠倒）
make web
# 2. 后端编译（单二进制交付）
go build -o grape ./cmd/server
```

- `go:embed` 在编译期收录 `web/dist`：只改 Go 不改前端时无需重跑 npm；只改
  前端必须重新编译二进制。`web/dist` 缺失时有占位页兜底，`go build` 不会
  失败，但交付前必须执行 `make web`。
- 运行配置初始化：`make config-init ARGS="--dir <目录>"` 从
  [internal/cmd/configinit/template/config.yaml](internal/cmd/configinit/template/config.yaml)
  输出模板（与 `configs/config.yaml` 逐字节一致，仅多一份头注，有测试
  强制），敏感项填值后即可 `go run ./cmd/server -conf <dir>` 启动。
- 构建信息注入：`make build` 按 [pkg/version](pkg/version/version.go) 契约
  经 `-ldflags -X` 注入版本号（`git describe`）、commit 短哈希与构建时间，
  `go run ./cmd/server version` 或服务日志中的 `service.version` 字段可读
  取；未注入的开发构建显示 `dev` / `unknown` 占位。

## 配置与密钥管理

- 密钥一律经 `${ENV:default}` 占位注入（如 `agent.llm.api_key`、
  `vector.embedders[].api_key`），仓库与配置模板不落明文。env source 仅
  识别 `KRATOS_` 前缀——环境变量形态为 `KRATOS_<层级路径大写>`（如
  `KRATOS_DATABASE_SOURCE` 覆盖 `data.database.master.source`）；无默认值
  的占位在变量缺失时展开为空串，应用侧按必填校验拒绝启动（fail-closed）。
- 模型密钥登记表：`secret` 段按业务键分组，形态为
  `secret.<业务键>.write`（写入版本指针）与
  `secret.<业务键>.versions.<版本>.<kind|key|public_key|private_key>`。
  当前登记组为 `module_key_encrypt`，`v1` 使用 `AES-256-GCM`（`key` 为
  base64 编码的 32 字节主密钥）。版本值经
  `${MODULE_KEY_ENCRYPT_V1:...}` 占位注入，env source 去掉 `KRATOS_`
  前缀后的键名即占位名，生产以 `KRATOS_MODULE_KEY_ENCRYPT_V1` 覆盖仓库
  内置的本地开发默认密钥；该默认值是「不落生产明文」口径的显式例外，
  禁止用于生产。登记表在装配期统一校验（组与版本非空、`write` 指针
  指向本组已登记版本、算法标识与支持集合精确匹配、字段取用与密钥长度
  合法），任一不满足即拒绝启动；缺少整个 `secret` 段或登记表为空同样
  拒绝启动（密钥缺失不降级运行）。注册表启动期固化，改配置需重启。
- 密文自描述：写入按所在业务键组的 `write` 指针选版本，输出
  `<基础名@版本>:<nonce>:<密文+tag>`；解密按首段自动选材料，业务代码
  不感知具体版本。密钥只来自装配期注册表、不随密文传播；加解密失败统一
  映射为模型密钥不可用，不区分「未登记 / 格式非法 / 认证失败」。
- 密钥运维：`make secretctl ARGS="algorithms"` 列出支持的完整算法标识；
  `make secretctl ARGS="keygen AES-256-GCM"` 生成可直接填入登记表的材料
  （首行 `kind:`，随后 `key:` 或 `public_key:` / `private_key:`）。密钥
  只写标准输出，不落日志、不写文件。
- 轮换与升级：轮换在业务键组内进行——登记新版本材料 → 组内 `write`
  指针切到新版本 → 重启 → 存量重加密 → 确认无旧版本密文残留后下线旧
  版本条目。复用版本号换材料会使旧密文不可解，禁止。多实例部署必须共享
  同一份登记表与各组 `write` 指针；指针切换的滚动窗口内新旧实例各写各
  版本（密文自描述均可解），存量重加密须在全部实例完成切换后执行。
- LLM 与 embedding 的 api_key 只在 HTTP 客户端配置面存在，从不进日志
  （模型层 logging 回调显式排除）；口令/令牌类日志统一走
  [pkg/redact](pkg/redact/redact.go) 注册表（password/token/tool_param/
  retrieval 四类；审计表与复现视图共用同一装配实例）。
- 配置结构（[internal/conf/conf.proto](internal/conf/conf.proto)）变更时
  同批更新 `configs/config.yaml` 与 configinit 模板
  （[internal/cmd/configinit/template/config.yaml](internal/cmd/configinit/template/config.yaml)，
  测试强制逐字节一致）。

## 数据库部署与角色拆分

- 执行顺序的单一事实源是
  [deploy.go](internal/data/pg_sqlc/deploy/deploy.go) 的 `DeployFiles`
  清单（41 个文件），一键部署 `make dbdeploy`（单事务、失败整体回滚）；
  手工顺序见 [deploy_db.md](deploy_db.md)。
- 角色拆分（[role.sql](internal/data/pg_sqlc/sqlc/role.sql)）：`grape_u`
  供应用运行连接（非超级用户，真实承受 RLS），`test_u` 供演示/验收，
  `grape_ops_u` 供运维库槽位（`data.database.ops`，env 占位
  `OPS_DATABASE_SOURCE`；BYPASSRLS 豁免行级安全、仍受 GRANT 面约束），
  消费方为框架会话清理接管面等无租户身份的维护面，业务请求路径不走。
  口令以 `{{GRAPE_U_PASSWORD}}` / `{{TEST_U_PASSWORD}}` /
  `{{GRAPE_OPS_U_PASSWORD}}` 占位，dbdeploy 执行前在内存中一次性替换，
  仓库与日志不落明文。CONNECT 授权依赖库名，由 dbdeploy 在事务内以
  `current_database()` 动态补齐。
- 应用 DSN 必须以 `grape_u` 连接；超级用户绕过 RLS，禁止作为运行角色。
- 时间口径：全库无时区 `timestamp` 列承载 UTC 墙钟
  （[internal/data/README.md](internal/data/README.md#时间口径)）。会话时区
  由 role.sql 的 `ALTER ROLE grape_u SET timezone TO 'UTC'` 兜底，进程时区
  由 [pkg/utc](pkg/utc/utc.go) 在入口固定——服务日志与事件 payload 的
  时间戳因此都是 UTC，按本地时间读日志须自行换算；部署无须设置 `TZ`
  环境变量。

## Agent 会话存储（agent schema 租户 RLS）

- 框架会话存储六张表（`agent.agent_session_*`，部署文件
  [agent_session.sql](internal/data/pg_sqlc/sqlc/agent_session.sql)）是
  trpc-agent-go 自管表：五张（session_states / events / track_events /
  summaries / user_states）带 `tenant_id` 与租户 RLS（与基线租户表同一条
  规则），租户隔离「RLS + 应用层」双保险——框架 SQL 不改、无 fork，租户
  绑定落在适配层自实现 Client（经框架 `storage.SetClientBuilder` 注册，
  见 [session_client.go](internal/agent/session_client.go)）：逐语句包
  事务、事务入口 `set_config('app.tenant_id', …, true)`，缺身份
  fail-closed；应用层兜底靠 userKey（`tenant_id:user_id`）编码
  （`EncodeUserKey` 单一代码点，AG-UI / ack / 审计共用），见
  [permission.md](permission.md)。存量库升级（加列回填 + 策略）随部署
  清单幂等重放。
- `agent_app_states` 豁免：应用级 state，grape 不在此存租户业务数据
  （仅框架内部机制），无 `user_id` 可回填，无租户列与策略，维持设施面
  例外。
- 清理归属：框架内置 TTL 清理不启用——它以无身份 ctx 发语句，租户 RLS
  下必然失败；过期清理由 grape 维护任务（`agentSessionMaintenance`，
  `biz.FacilityMaintenance` 契约）经 ops 槽（`grape_ops_u`，BYPASSRLS）
  承担，语义与框架内置清理一致（软删），TTL 取 conf
  `agent.session_storage` 四项（0 = 永不过期即无清理对象，默认全零）。
- 访问控制：库内授权授予 `grape_u` 与 `grape_ops_u`；会话事件含原始
  提示词与工具结果，属敏感数据面——保留期见下文统一节；不得把租户业务
  数据写入框架会话表。
- 向量表 `agent.agent_document` 同为设施面（无 RLS，租户隔离由应用层
  VectorStore 适配器强制），授权收窄到该表、不覆盖 agent schema 全表。

## 内嵌对象存储（OSS，数据落 PG）

`conf.oss.enabled=true` 且 sys_config `oss.provider=local` 时，服务在
`/s3/` 前缀内嵌标准 S3 API（gofakes3，SigV4 鉴权），数据落 `oss_object`
表；业务侧只认 aws-sdk-go-v2 S3 客户端，端点事实在 sys_config 的
`oss.*` 配置键。专题文档见
[internal/data/pg_sqlc/oss/README.md](internal/data/pg_sqlc/oss/README.md)。

- **启用步骤**：1) 按 deploy_db.md 部署（`schema/93_oss.sql` 已入清单，
  历史库需按该文件补建表，或全量重建库）；2) 经管理端（平台根租户）配置
  `oss.access_key` / `oss.secret_key`（明文口径见 permission.md「明文
  密钥的存储口径」，种子不含、缺失时装配期拒绝启动）——provider /
  endpoint / bucket / region 已随种子给出缺省；3) 打开 `oss.enabled`
  并重启（开关在 conf，路由挂载是启动期装配事实，改 sys_config 不重挂）。
- **反向代理**：SigV4 签名覆盖 Host 头，前置 Nginx/LB 必须原样透传
  `Host`（禁止代理层改写域名后再转发，如 `proxy_set_header Host
  $host` 是必要项而非可选项）；`X-Amz-*` 与 `Authorization` 头同样
  原样透传。预签名 URL 支撑前端直传直下载，URL 携带本服务对外地址
  （`oss.endpoint`），SPA 与服务同源部署时无跨域问题；跨域挂载由外部
  OSS 自身的 CORS 策略承担。
- **限流**：单对象 ≤ 20MB（服务端按 Content-Length 拒绝，EntityTooLarge）。
  后端只实现简单上传；multipart 请求由 gofakes3 默认内存 uploader 兜底，
  complete 时整体走 PutObject、同受限流（分片在内存累积，对大文件无收益），
  大文件直传需切换外部 OSS。
- **切换真实 OSS（MinIO / AWS S3 / 阿里云 OSS）**：业务只认 S3 协议，
  仅改 sys_config——`oss.provider` 改为对应取值（本服务随即不挂 `/s3/`）、
  `oss.endpoint` / `oss.bucket` / `oss.access_key` / `oss.secret_key` /
  `oss.region` 改为外部端点事实，下一次调用即生效（客户端每次调用现场
  解析）；`oss.enabled` 可保持 true（客户端继续可用）。存量对象迁移
  （PG → 外部桶）是运维数据搬运，应用不内置。
- **保留期**：`oss_object` 无独立保留期，对象生命周期随业务调用
  （写入/删除经 `biz.ObjectStore`）；无清理任务，容量治理归运维
  （按 bucket / 时间维度的 SQL 清理即可，设施面无 RLS 不涉租户策略）。

## SSE 与超时治理

AG-UI 长流的治理方案（`configs/config.yaml` 有逐项注释）：

- `server.http.timeout: 0s`——Kratos 入站 filter 不对全部路由统一限时
  （1s 会截断 SSE 长流：写循环监听请求 ctx.Done）；
- `server.http.request_timeout: 1s`——普通路由超时由 server 层路由级超时
  中间件按此值恢复；agent 前缀（`agent.agui.base_path`，默认 `/agui`）在
  跳过名单内不施加；
- `server.http.embedding_request_timeout: 60s`——同步调用嵌入端点的路由
  （知识条目新建/更新/重建索引、知识检索）改按此值限时：摄取逐块串行
  向量化，耗时随切片数增长，本地模型（如 Ollama）空闲卸载后首次调用含
  加载耗时（实测 1s 以上），按 `request_timeout` 会截断摄取并报
  `DOCUMENT_INDEX_FAILED`。未配置时回落 `request_timeout`；登记表在
  `internal/server/timeout.go`，新增同步调用嵌入端点的路由须登记；
- `agent.agui.timeout`（默认 1800s）——单次 AG-UI 运行的服务端兜底超时，
  同时是未决确认的最终结算时钟（超时由 ack 结算为拒绝）；
- `agent.agui.heartbeat_interval`（默认 15s）——SSE 心跳，保持中间设备不
  掐空闲流；反向代理/负载均衡的读超时必须大于心跳间隔。

部署检查：前置 LB/Nginx 的 `proxy_read_timeout`、连接空闲超时须大于
`agent.agui.timeout` 或至少显著大于心跳间隔，否则长流被中间层静默掐断。

## 运行并发限流

`agent.agui.max_concurrent_runs`（默认 0 = 关闭）：按认证身份（userKey）
限制同时在途 chat 运行数，超限以 429 拒绝（固定文案，前端错误横幅可见）。
`/history`、`/cancel`、`/sessions`、事件窗口与 ack 确认路由不受限。取舍：

- 只做「并发上限」单一维度，不做请求速率（速率突刺由运行超时与
  `MaxToolIterations` 收敛）；
- 恢复路径续跑（ack 决定触发的网关代执行/续跑）不经 chat 入口，不受门控
  限制、也不计入活跃连接 gauge——在途决定数与活跃连接数有既定口径差；
- 计数为进程内内存态，多实例下是**每实例**上限；全局治理需外部协调面
  （网关按身份做信号量或配额服务）。

## 多实例与会话粘性

ack 的已知限制：**确认决定与运行必须同进程**。live 路径的确认等待者在本
进程内存中，决定请求被 LB 分到另一实例时等价于孤儿确认，走 recovery 路径
（网关代执行或合成拒绝）而非原运行继续。多实例部署口径：

1. 负载均衡按会话粘性路由：粘性键用会话归属（AG-UI/ack 请求体或查询参
   里的 threadId；不可得时退化按认证身份 userKey 粘性）。cookie/源 IP 粘性
   在跨设备场景下不成立，不推荐。
2. 实例缩容/崩溃时，其会话的在途确认由接管实例的 recovery 路径恢复（重启
   后孤儿确认：网关代执行工具并续跑，或合成拒绝续跑）——功能上不丢决定，
   但 live 等待被拆成「拒绝 + 恢复续跑」两段，前端表现为一次额外工具执行
   或拒绝结算；这是粘性失效时的既定降级语义，不是缺陷。原实例仍存活时
   track 事件按 flush 间隔（默认 1s）批量落库：决定若在这一窗口内到达另
   一实例，续跑的工具结果会先于原运行的工具调用事件入库，该会话此后无法
   按序归约（`/history` 报 tool call result without completed call）——
   人工确认通常不会落入该窗口，自动化即时决定的客户端依赖粘性路由规避。
3. ackhttp 不鉴权，grape 在挂载点以归属守卫
   （[ack_guard.go](internal/agent/httpapi/ack_guard.go)）强制 404；live 决定
   的结算归属（按会话属主而非决定者清指针、落许可）由 ack 保证，口径见
   [internal/agent/README.md](internal/agent/README.md#ack-归属守卫)。
4. 在途输出中继（[internal/agent/relay](internal/agent/relay/relay.go)）
   同为**每实例的内存态**（与 ack 等待者表、运行门控同口径）：刷新/断连后
   的恢复跟流（`POST /dialogue/history?follow=true`）被分到另一实例时，
   那里没有在途运行的内存缓冲，请求回落查库轮询——即中继上线前的既有语
   义（落库间隔 + 轮询间隔的攒批续播），功能不丢、实时性降级。跟流进行
   中承载实例缩容，流随连接断开，前端重连后按同一规则重新择源。进程重启
   同理：缓冲不落库，重启后的恢复一律查库。

## 优雅停机

停机走 SIGTERM（kratos 监听后逆序停传输面），禁止 SIGKILL——进程强杀可能
丢失 flush 周期内的最后一条 SSE 事件（ack 已知限制）。

1. Kratos 停传输面（HTTP / gRPC / 维护任务，停止接入新连接）；
2. main 的 defer 触发 wire cleanup，逆序于构造：agent core runner 关闭
   （在途运行被取消，按取消语义清理待确认指针——粘性实例缩容时在途确认由
   其他实例 recovery 兜底）→ embedder → 向量留痕装饰器与向量仓储 → 框架
   会话池 → 业务连接池 → OTel exporter shutdown（span flush）。

完整顺序以 `cmd/server/wire_gen.go` 生成的 cleanup 链为准，改依赖注入后
`make generate` 刷新；本文只描述语义，不复制清单。

## 保留期与归档统一口径

各数据面的保留期策略与执行机制（统一裁定；**归档/清理任务不随应用交付**，
执行归运维——cron 定时或手动 SQL）：

| 数据面 | 保留策略 | 执行口径 |
| --- | --- | --- |
| 框架会话（`agent.agent_*` 六表） | conf `agent.session_storage` 四项 TTL（0=永不过期，默认）；track 事件 TTL 0 沿用 session TTL | 框架内置清理不启用（RLS 下无身份必然失败）；grape 维护任务经 ops 槽接管（软删，语义同框架），调整即改 conf 重启 |
| ack 未决确认 | **不设 TTL**：保持到决定或会话删除，与会话 TTL 同生命周期 | 无需执行 |
| 终态审计（`agent_tool_call_log` / `agent_confirmation_log`） | 证据面，默认全量保留；建议按合规要求定（如 180 天） | 超期行 `DELETE WHERE created_at < now() - interval '…'` 分批删除；归档目标由运维环境定 |
| 检索留痕（`agent_retrieval_log`） | 同审计口径（append-only 证据面） | 同审计执行口径；两表可共用同一 cron 窗口 |
| 管线调用日志（`agent_pipeline_call_log`） | 同审计口径（append-only 证据面） | 同审计执行口径；三张留痕表可共用同一 cron 窗口 |
| 授权吊销行（`agent_tool_grant.revoked_at` 非空） | 吊销是审计语义行，保留供追溯；查询面已过滤 | 同审计口径批量清理；清理后同键重授无历史可查，属预期 |
| 向量切片（`agent.agent_document`） | 现行切片无独立保留期；重摄淘汰行（`metadata.superseded_at` 非空）保留期 = 检索留痕保留期（由运维按合规要求定，如 180 天；超期后可反查的留痕行已不存在） | 清理退役行按 `superseded_at` 早于保留期分批 `DELETE`（见下 SQL）；条目删除与删库仍物理删除 |
| 事件设施（`grape_event.event` / `event_claim`） | go_event 保留窗口缺省 7 天（超窗且无活跃租约的行由库内惰性清理删除，被取代行一并收口） | 库内自带清理，无需运维 cron；failed 重放窗口 = 保留窗口（见「事件设施」节） |
| 对象存储（`oss_object`） | 无独立保留期，随业务写入/删除（`biz.ObjectStore`） | 无清理任务；容量治理归运维（设施面无 RLS，按 bucket/时间的 SQL 清理即可），口径见上「内嵌对象存储」节 |

**向量退役行与孤儿结论**（清理归运维，不设应用内任务）：重摄是差量
对账，旧切片不物理删除，标记 `superseded_at`（RFC3339）退役——
这是复现反查「留痕行候选 ID → 命中当时原文」的前提，退役行与现行行在
保留期内共存，读面（检索固定条件、管理页分片枚举、`Count`）以
`superseded_at IS NULL` 排除，`Get` 反查不过滤。清理 SQL（super/属主连接
执行；`<检索留痕保留期>` 换成与留痕表一致的 interval 文本，如 `180 days`；
单轮限量、**重复执行至返回 0 行**，避免长事务与锁膨胀）：

```sql
DELETE FROM agent.agent_document
WHERE (tenant_id, id) IN (
    SELECT tenant_id, id
    FROM agent.agent_document
    WHERE metadata->>'superseded_at' IS NOT NULL
      AND (metadata->>'superseded_at')::timestamptz < now() - interval '<检索留痕保留期>'
    LIMIT 1000
);
```

- **膨胀提示**：重摄频繁的库（每次重建索引、切分参数反复调整、批量重导）
  会按版本累积退役行，单库行数 ≈ 现行切片数 × 保留期内重摄次数。退役行
  仍占向量表行空间，并同样进入该维度的表达式部分 HNSW 索引与词法 GIN
  索引：is-null 是检索后的过滤条件（不参与索引裁剪），退役行越多，检索
  扫描与排序的无效行越多，延迟上升、同 `LIMIT` 下的有效召回也被稀释。
  容量与延迟敏感环境应缩短退役行保留期，或对高频重建的库改用「先删条目
  切片再重摄」的运维脚本（会牺牲该库的复现反查能力）。
- **孤儿面变化**：物理删除通路只剩显式下线（删条目 `DeleteByFilter
  (document_id)`、删库 `DeleteByFilter(kb_id)`）与上述运维清理。对账本身
  不自造孤儿：不在新批的现行行必被标记为退役，退役行由保留期清理收口。
  残余风险仍是「标记退役与写入之间崩溃」的中间态——重摄同一来源即可
  补偿（确定性 chunk ID + 差量对账幂等）。若将来引入不经 `DeleteByFilter`
  的文档删除路径，必须在 permission.md 的 super 管理口径下补清理义务说明
  （应用层孤儿清扫或运维 SQL）。
- **条目删除**：物理删除切片后不再有复现反查价值，复现页按
  `kb_document.deleted_at` 标注条目下线。

## 事件设施（go_event，知识条目异步摄取）

条目新建/正文更新/重建/上传的向量化走事件：请求侧在业务事务内 outbox 登记
（`grape_event.event` 行 + kb_document 同步中状态原子同生），消费侧认领执行
（租约 30s、心跳 lease/3 续租、重试上限 5、指数退避 1s→1h、合并键
`kb_index:<租户>:<条目>` latest-wins）。运维口径：

- **事件表自清理**：`grape_event.event` / `event_claim` 由 go_event 惰性
  保留期清理（缺省 7 天，超窗且无活跃租约的行删除，被取代行一并收口），
  不设运维 cron。窗口边界 = 重试上限 × (最大处理时长 + 最大退避) + 余量：
  当前口径（5 次 × 29min handler 超时 + 秒级退避）远小于 7 天；调大
  eventbus 的 MaxProcessing 时须复核保留窗口（`pgxc.WithRetention`）。
- **失败可见与重放**：事件重试耗尽由认领侧直接置终态 failed（不经业务
  handler），对应条目的同步中状态由介质维护扫尾复位（`fn_sweep_stale_kb_
  indexing`，维护任务 1h 一轮：事件终态对账按事件侧 last_error 回写失败
  原因，超 2 小时无终态的写固定超时摘要）。终态 failed 事件可经 go_event
  Admin 的 `ReplayFailed` 重放（当前未暴露运维 API，需要时以一次性工具或
  SQL 口径接入），重放后条目须重新发起重建（事件与目录行的幂等字段以
  新事件为准）。
- **消费停机语义**：消费任务随应用启停；停机期间事件积压（轮询 5s 兜底 +
  LISTEN/NOTIFY 就近唤醒），重启后按认领续作，不丢不重（at-least-once，
  handler 以事件 ID 幂等）。多实例消费安全：认领经 `FOR UPDATE SKIP
  LOCKED` 与租约 CAS，同一事件不会被两个实例同时处理（接管场景除外，
  表现为重复摄取，结果幂等）。
- **启动自检**：应用以 DML 账号连接，事件表结构缺失或漂移（部署清单的
  `99_goevent.sql` 未执行或 go_event 升级未重导出）在启动期拒绝（Verify）。
  升级 go_event 后按其 `pgxc.Statements` 重新导出固化该文件，随部署清单
  执行。

## 指标与告警

`/metrics`（免认证、链外直挂，Prometheus 文本格式）承载两族指标：

- 设施诊断：data 各能力目录的 `FacilityDiagnostics` 原始样本 +
  `grape_diagnostics_scrape_errors_total`（按设施分列的采集失败计数）；
- agent 运行面：`grape_agent_sse_active_connections`（活跃 SSE 运行数
  gauge）、`grape_agent_run_limit_rejections_total`（限流拒绝 counter）、
  `grape_agent_tool_calls_total`（工具终态 counter，tool/status 分列）、
  `grape_agent_tool_call_duration_seconds`（工具耗时 histogram）。新指标
  族的扩展与接线口径见
  [internal/ops/README.md](internal/ops/README.md)「接入要点」。

告警规则建议归监控配置层：拒绝计数突增（限流过低或客户端失控）、活跃连接
长时高位（运行悬挂）、工具 error 占比突增（下游故障）、设施采集失败
（存储异常）。

## API 契约面与 openapi 口径

`openapi.yaml` 由 proto 生成（`make api`），**只覆盖 proto 契约面**。
手写端点不在 openapi 中，也不做假条目——手写端点没有 proto 契约，条目只能
手维护、必然漂移。手写端点的三层归属（server / service / agent）与新增
归属规则见 [internal/README.md](internal/README.md#手写端点归属)；`/metrics`
与静态托管链外免认证，其余手写业务端点经 Kratos 中间件链（认证生效，无
令牌 401 有测试守卫）。

## 框架升级检查单

trpc-agent-go / trpc_agent_go_ack / pgx 升级时逐项核对（当前基线：
trpc-agent-go v1.12.0 + server/agui v1.12.0 + session/postgres v1.12.0（三者
经 `replace` 指向 fork `github.com/JNinng/trpc-agent-go` 的 `v1.12.0-1` /
`server/agui/v1.12.0-1` / `session/postgres/v1.12.0-2`）+ ack v0.3.1 +
pgx v5.11.0；对照各上游 tag 仓库）：

1. **session schema diff 义务**：以新版本 session/postgres 建表模板 diff
   [agent_session.sql](internal/data/pg_sqlc/sqlc/agent_session.sql)（表结构
   须与框架 verifySchema 期望逐列一致，索引名由框架内部 builder 计算、改名
   即断）；历史库另出迁移脚本，运行期 `WithSkipDBInit(true)` 不做 DDL。
   漏 diff 的症状是启动后首个会话读写报结构错误。
2. **ack decide 响应形状**：决定审计面
   （[ack_audit.go](internal/agent/httpapi/ack_audit.go)）解析 200 响应体取
   生效路径（`{"path": ...}`）；响应结构变更会让审计面静默放弃确认行
   （记日志）。升级 ack 后必跑
   [audit_wire_test.go](internal/agent/audit_wire_test.go) 全套。
3. **pgx 升级**：回归 RLS 三层判定与 IdentityTx 的 `set_config` 行为（全套
   `go test` + `GRAPE_TEST_ADMIN_DSN` 门控的存储集成测试）。
4. **框架观测面**：trpc-agent-go 日志门面与 Tracer 桥接在
   internal/telemetry（进程级全局桥接），上游观测 API 变更时只动该层。
5. **AG-UI runner 的事件通道契约**：在途输出中继的 tee 装饰器
   （[relay_runner.go](internal/agent/relay_runner.go)）把主 runner `Run`
   返回的事件通道当作运行事件流的全集，依赖两点——(a) 通道承载下游可见
   的每一条事件（含真实运行的 `RUN_STARTED`、ack 续跑输入的
   `TOOL_CALL_RESULT`、RunHook `Emit` 的确认事件），且恰在运行结束时关
   闭；(b) 装饰器转发的可选能力 `aguirunner.Canceler` /
   `aguirunner.MessagesSnapshotter` 仍是 `server/agui/service` 对 runner 做
   类型断言的全部。升级 trpc-agent-go 后重跑 relay 与 relay_runner 测试，
   并检查 `server/agui/service` 是否对 runner 新增了可选接口断言——有则
   须同步转发，否则对应路由返回 501。

## 工具重试次数口径

审计与复现视图的工具重试次数（`agent_tool_call_log.retry_count`）恒记 0：
工具重试在框架执行面内部收敛，终态只见最终一次，框架不对外暴露重试计数
（v1.11.2 无可采集回调）。前端不呈现该字段，后端不补采——若上游将来在
工具终态回调透出重试计数，经 auditTool wrapper 单点补采即可，契约字段已
就位。
