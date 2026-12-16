# BK-CI Agent V2 架构设计（RFC）

> **r13 · 2026-12-15 · 第一期实现与验收**。本版定义 WebSocket 直推、任务生命周期和 V1 兼容边界。实施清单与本地验证见 §10，放量前还需执行 §12。
>
> **第一期优先消除 Agent 的高频空轮询。** V2 只用 WebSocket 接收控制消息。构建按空位和队列快照匹配后直接派发，升级只推候选机器，配置按变化推送。V1 继续 HTTP 轮询。后台按协议分别实现派发、心跳写入和升级判断，保留共同的选机、队列与灰度额度。无法使用 WebSocket 的机器留在 V1。

快速查阅 [队列快照与启动回滚](#queue-retry)、[升级决策](#upgrade-policy)、[实施清单与验收](#phase-one)、[首轮审计记录](./bk-ci-agent-v2-review-followup.md)、[第二轮审查与一期取舍](./bk-ci-agent-v2-review-f01-f17.md)、[第三轮独立审查处理记录](./bk-ci-agent-v2-review-third.md)。

## 变更记录

| 版本 | 决策 |
| --- | --- |
| r1–r9 | 确定 Go 网关、复用现有域名、双轨分流、直接派发与只读诊断的协议基础 |
| r10 | 增加替换前自检、备份和手工回滚。该版的双传输、离线启动、跨重启接管及可靠补报要求由 r11 取代 |
| r11 | 保留 WS 直推与 V1 业务语义。去掉长轮询、降级注册、跨进程任务状态和独立升级策略。保留独立监控采集、进程优先级保护及相关小修复 |
| r12 | D3 纯快照。每两秒按现有队列表生成一份快照，网关结合当前连接空位触发领取。替换 r11 的派发钩子、忙碌标记和游标补扫 |
| **r13** | V2 后台业务和 SQL 独立维护，保留 D3 调度和现有兼容边界。详见[后台维护边界](#backend-ownership) |

---

## 1. 背景与目标

### 1.1 负载从哪里来

V1 每 5 秒调用一次 `doAsk`。[ThirdPartyAgentService.ask](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/ThirdPartyAgentService.kt) 每次处理心跳，并按开关检查构建、升级、Pipeline 和 Docker 调试，部分逻辑还要跨服务调用。没有新任务的机器也会请求后台。

按 5 万台持续在线、均匀上报估算，实际容量和峰值待压测。以下各行单位不同，不能直接相加或据此推断 CPU 降幅。

| 项目 | 5 万台的平均量级 | 后台实际工作 |
| --- | ---: | --- |
| 全 V1 基线 | 10,000 次 `ask`/s | Dispatch 接收 HTTP 请求，并执行启用的子任务 |
| 全 V2 正常空闲 | **0 次周期性 `ask`、构建领取、升级检查、配置查询 HTTP 请求** | 无任务时不触发这四类业务查询，WS 内也不定时调用 `ask` |
| V2 队列快照 | 集群每 2 秒一条分组查询 | 各 Dispatch 副本竞争现有 Redis 锁。成功者广播一份快照，每个 Gateway 接收一份，队列为空也发布 |
| V2 保活 | 约 1,667 次 Ping/s 和同量 Pong | 在 Gateway 终止，不进入业务服务 |
| V2 周期状态 | 约 833 条 metrics/s，另有任务变化事件 | 经网关、MQ 交给 Environment，复用心跳数据。不让每条 metrics 再触发 Dispatch 查机、清忙碌标记或查队列 |
| V2 升级 | 0 个候选时 0 条升级指令 | 复用原有后台选机。普通批次若每 30 秒推 500 台，平均约 17 次调用/s，有批次峰值，详见 §4.4 |

混合部署时，周期 `ask` QPS 约为在线 V1 台数除以 5。WS 握手、真实业务调用、已有结果上报和文件传输仍有 HTTP 开销。验收同时看网关、Dispatch、Environment、DB、Redis、MQ 的实际负载。

### 1.2 第一期边界

| 情况 | 处理方式 |
| --- | --- |
| 正常运行 | 共用选机、队列、并发限制、Worker / Docker 执行、任务完工与超时。派发、注册心跳和升级判断按协议分别实现 |
| WS 闪断或网关重启 | Agent 进程仍在，已有任务继续运行。退避重连，注册时带上当前内存中的任务 |
| Agent 进程或机器重启 | 从空任务表开始。放弃管理旧 Worker 和容器，不扫描、不接管、不主动清理它们，不跨进程去重 |
| 后台不可用 | 请求按正常网络错误结束。连接断开就重连，后台恢复后继续正常流程。允许任务失败、回执丢失或延后调度 |
| 协议切换与调度快照 | 保留最近一次成功注册的模式。允许短暂陈旧、个别调度失败或任务丢失，沿用原有启动和作业超时 |
| 新装与升级 | 发布 V2 制品后，新安装直接使用 V2。存量机器沿用原有升级名单和批次 |
| 重复安装 | 安装侧防止复制身份，保留已有单副本提示和日志，跨副本冲突人工处理 |
| 监控和进程 | 保留独立采集器、Agent / daemon 进程优先级与 OOM 保护、stderr 处理。与建连及任务状态分开验收 |

### 1.3 本期不做

- 不在 V2 内实现 HTTP 长轮询、自动切回 V1 或离线授权。发布前先确认 WS 可用，已升级机器暂时断网时只重连 WS。
- 不承诺跨 Agent 重启、跨后台停机的无损恢复或恰好执行一次。沿用 V1 对遗留任务的处理边界，风险见 §11。
- 不引入分布式重复安装仲裁、升级失败状态机、全新调度系统或独立的灰度规则。
- 独立的 Pipeline 远程命令（`ci.pipeline.exec`）暂缓改造。普通 CI 流水线的 Worker、Docker 派发与完工仍是一期核心验收项。
- 跨项目迁移沿用已有换绑流程。本期不做旧连接自动迁移或身份转换。正常共享构建机仍须按归属项目路由，按使用项目执行任务。
- 已有只读诊断能力保持兼容。诊断扩展、插件和 AI 不阻塞第一期发布。

---

## 2. 总体架构

### 2.1 拓扑

```mermaid
flowchart TB
    V1["V1 Agent"] -->|"原 HTTP ask"| OR["现有 OpenResty"]
    OR -->|"V1"| D["Dispatch · 选机与构建队列"]
    A["V2 Agent · 在进程内管理任务"] <-->|"WSS /agent-v2/ws"| OR
    OR <-->|"Upgrade"| G["agent-gateway · 多副本"]
    D -->|"构建、Docker 调试"| G
    E["Environment · 注册、升级策略、配置"] -->|"升级、配置、Pipeline、卸载"| G
    G -->|"鉴权和同步注册"| E
    G <--> R["Redis · 会话路由与副本租约"]
    G --> M["RabbitMQ"]
    M -->|"离线和状态上报"| E
    D -->|"队列快照"| M
    M -->|"每个副本一份"| G
    M -->|"空位匹配后的领取请求"| D
    A --> J["复用 job、Docker、upgrade、pipeline、imagedebug"]
    C["独立采集器"] -->|"独立上报"| T["监控后台"]
```

### 2.2 复用边界

- 网关负责鉴权、连接管理、路由、按空位匹配快照和消息转发，不连业务库。业务侧继续通过内网 HTTP/JSON 调用网关，按已有身份绑定限制方法。
- Dispatch 只在实际领取时复核注册协议。V2 使用同一条 WS 发送任务并收取接单响应，Agent 收到通知后无需再通过 HTTP 领单。
- Environment 沿用现有注册、配置和升级规则。Agent 通过 WS 上报任务与版本信息，监控采集器独立运行。
- 继续使用原有文件下载、日志传输、Worker 通信和实际完工回调。第一期优先消除高频空请求，避免同时重写这些低频或有实际数据的路径。

<a id="backend-ownership"></a>

### 2.3 后台维护边界

新增功能优先改下表中的 V2 类。修复 V1 时也要先判断是否涉及共享的数据或入口。两版实现允许独立演进，跨版本不变量应各自有测试覆盖。

| 改动场景 | V1 入口 | V2 入口 |
| --- | --- | --- |
| 取队首、认领与失败回队 | `ThirdPartyAgentBuildDao` | [V2BuildDao](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/dao/v2/V2BuildDao.kt) |
| 组装构建、派发与启动通知 | `ThirdPartyAgentService` | [V2BuildDispatcher](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/V2BuildDispatcher.kt)、[V2BuildService](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/V2BuildService.kt) |
| Docker 构建凭据与镜像调试 | `ThirdPartyAgentDockerService` | [V2DockerService](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/V2DockerService.kt)、[V2DockerDebugDao](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/dao/v2/V2DockerDebugDao.kt) |
| 注册、心跳与上下线 | `ThirdPartyAgentMgrService`、`ThirdPartyAgentHeartbeatUtils` | [AgentV2ControlService](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2ControlService.kt)、[AgentV2Dao](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/dao/thirdpartyagent/v2/AgentV2Dao.kt)、[AgentV2HeartbeatStore](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2HeartbeatStore.kt)、[AgentV2ActionService](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2ActionService.kt) |
| 升级候选与组件判断 | `AgentUpgradeJob.checkV1Upgrade`、`UpgradeService` | [V2UpgradePolicy](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/V2UpgradePolicy.kt) |
| 配置、删除、远程命令与采集器清单 | 原管理、安装和轮询入口 | [AgentV2Hooks](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2Hooks.kt)、[AgentV2PipelineDao](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/dao/thirdpartyagent/v2/AgentV2PipelineDao.kt)、[V2CollectorManifestService](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/V2CollectorManifestService.kt) |

**仍需同时验证两版的改动**

- 安装包、首次导入、管理端改配置和删除机器都来自同一入口。更新提交后，V2 负责读取配置、过滤协议和推送。删除后任何协议的迟到注册和心跳都不能重新启用机器。
- 两版共享 Agent 身份、节点、最近注册协议和心跳数据格式。V1 启动成功写回 `HTTP_V1`，V2 注册成功写入 `WS_V2`。分别处理在线状态，避免同一台机器被两个定时任务判离线。
- 选机、入队、底层凭据服务、完工回调和启动超时仍服务两版。Docker 凭据的项目选择和跨项目模板实例校验由两版分别实现。领取和回队分别实现，操作同一条队列记录。禁止双写队列或并行增加全量扫描。
- 升级沿用一次候选扫描、一份名单和一份额度。修改共享的项目范围、组件锁、升级标记或版本配置时，覆盖混合机器池和最后一个名额。

---

## 3. 协议设计

### 3.1 传输

| 项目 | 约定 |
| --- | --- |
| 入口 | 复用现有域名 `/agent-v2/ws` 和 OpenResty Upgrade 转发，支持 `.cert`、`HTTP(S)_PROXY`、`NO_PROXY` |
| 消息 | `gorilla/websocket`，每条二进制消息一个 Protobuf `Envelope`，业务载荷可用已有 JSON DTO |
| 大小与并发 | 单帧上限 1 MB，流数据分片。单写协程和双优先级队列优先处理控制消息和派发 |
| 保活 | 网关每 30 秒 Ping，收到 Pong 或数据刷新读超时。90 秒无数据断开，无须转发心跳到后台做连接探活 |

### 3.2 鉴权与注册

```mermaid
sequenceDiagram
    participant A as Agent
    participant G as Gateway
    participant E as Environment
    A->>G: WS 握手，首次带已有 Agent 凭据
    G->>E: 首次验证身份
    E-->>G: 验证通过
    G-->>A: 101 Switching Protocols
    A->>G: sys.register（本机版本和本进程任务快照）
    G->>E: 同步注册
    alt 注册成功
        E-->>G: 已更新模式及状态，返回完整配置
        G-->>A: RegisterAck（配置、内存 Token）
        G->>G: 发布已注册会话路由
        A->>G: 应用配置后发送 ci.build.wait
        G-->>A: 确认当前接单意向
    else 后台暂不可用
        G-->>A: 本次注册失败，关闭连接
        A->>A: 退避后重新连接
    end
```

- 首次握手使用现有 `X-DEVOPS-PROJECT-ID`、`X-DEVOPS-AGENT-ID` 和 `X-DEVOPS-AGENT-SECRET-KEY`。依赖超时或异常按临时失败返回，身份拒绝按鉴权错误处理。取消后台不可用时通过缓存密钥摘要放行的路径。
- 同进程重连可以使用内存中的 Ed25519 Token。网关验签并校验吊销状态，Token 过期时按正常身份重新认证。即使复用 Token，每次连接仍须完成同步注册。
- 沿用 72 小时 Token、剩余不足 1/3 时续签、密钥轮换、吊销、握手限速和 `Retry-After`。删除和重装保留现有吊销与踢连接机制。
- 只有同步注册取得完整有效配置才能确认注册。失败不下发空配置，不允许接新任务，不靠上线事件补写注册。身份握手探测不发 `sys.register`，避免升级前探测挤掉真实连接。

### 3.3 Agent 与网关协议

[agent_tunnel.proto](../../../protocol/tunnelv1/agent_tunnel.proto) 是字段编号和消息定义的来源。删减传输方式时保持既有字段编号，HTTP 长轮询专用逻辑移除。第一期约定如下。

| 消息 | 用途 |
| --- | --- |
| `sys.register` / `RegisterAck` | 上报本机及组件版本、任务、能力、指纹和 `ws` 传输标识。成功响应包含会话 ID、Token、到期时间、指标周期和完整配置 |
| `sys.metrics_report` | 默认 60 秒及任务变化时上报。附带已应用的配置摘要，复用现有状态通路 |
| `sys.config_update` | 推送完整配置及摘要，规则见 §4.3 |
| `ci.build.wait` | Agent 注册成功和可接单状态改变时上报普通、Docker 两个布尔值。网关确认，未确认时按原请求 ID 重发 |
| `ci.build.start` / `BuildStartAck` | 直接推送任务，回应 `ACCEPTED`、`BUSY` 或 `RETRY_LATER`。接单结果与执行结果分开 |
| `ci.upgrade.start` | 只向候选机器推送需要升级的组件。通过 `invoke` 收取是否实际进入升级的答复 |
| `ci.docker_debug.start` / `ci.pipeline.exec` | 按需派发，复用已有执行和结果路径 |
| `sys.state_report`、`sys.uninstall`、`GOAWAY` | 当前进程事件、卸载、错峰摘流。去掉本地持久化发件箱及其专用确认流程 |

### 3.4 网关对内接口（`/internal/v1`）

调用方经 Consul 访问任意网关副本，连接不在本副本时，网关查路由后**内部一跳转发**。网关凭独立的服务令牌识别调用方，`caller` 必须与令牌匹配。跨副本转发保留原身份。

所有副本从密钥管理服务注入一致的配置。请先下发凭据并验证代理，再开启 V2 灰度。缺少必填项或重复使用服务令牌时网关会拒绝启动。

| 配置项 | 用途 |
| --- | --- |
| `AGW_TOKEN_ACTIVE_PRIVKEY_B64` | 所有副本共用的 Base64 编码 Ed25519 种子（32 字节）或私钥（64 字节）。轮换时配套设置 `AGW_TOKEN_ACTIVE_KID`、`AGW_TOKEN_PREV_KID` 和 `AGW_TOKEN_PREV_PUBKEY_B64` |
| `AGW_SECRET_HASH_SALT` | 所有副本共用的随机盐。当前实现必填，用于鉴权请求摘要。移除降级缓存后按握手去重逻辑核对用途 |
| `AGW_ENVIRONMENT_URL` | 回源 Environment 的可信内部服务根地址或代理前缀 |
| `AGW_SERVICE_JWT_KEY_FILE` | 直连启用服务 JWT 的 Environment 时，指定与后台验签公钥配对的 RSA 私钥文件（Base64 编码的 PKCS#8，至少 2048 位）。按目录只读挂载 Secret，代理已代签时留空 |
| `AGW_SERVICE_PROFILE`、`POD_IP` | 用于服务 JWT 中的部署环境和网关实例地址 |
| `AGW_METRICS_INTERVAL_SEC` | 注册时下发给 Agent 的指标上报间隔，单位为秒，默认 60，范围 5 至 3600。调整后在下次注册时生效 |
| `AGW_SERVICE_TOKEN` | 网关回源 Environment 使用的系统令牌 |
| `AGW_DISPATCH_TOKEN`、`AGW_ENVIRONMENT_TOKEN` | 分别配置到 `agent.v2.gateway.dispatch-token` 和 `agent.v2.gateway.environment-token`。单体部署须使用两个不同的值，分服务部署兼容各自原有的 `agent.v2.gateway.service-token`。Environment 还可吊销已删除的 Agent |
| `AGW_ADMIN_TOKEN`、`AGW_PEER_TOKEN` | 管理端可执行 drain、kick 和 revoke。副本间的运维凭据仅可执行 kick |
| `AGW_DIAG_TOKEN`、`AGW_AI_BRIDGE_TOKEN` | 可选，未配置时对应诊断调用方无权访问 |

网关回调 Environment 的 `verify` 和 `register` 时保留 `X-DEVOPS-TOKEN`，禁止跟随重定向。配置私钥后同时发送 `X-DEVOPS-JWT-TOKEN`。每个网关进程共用一份 RS512 令牌，有效期 10 分钟，每 4 分钟重新读取密钥文件并刷新。密钥无效时初始化或刷新失败，禁止降级发送。该私钥仅提供给受信任的网关，与 Agent 会话的 Ed25519 密钥分开管理。

直连时 `agent.v2.gateway.url` 指向网关根地址，`X-DEVOPS-TOKEN` 携带调用方令牌。通过 OpenResty 访问时 URL 以 `/agent-gateway` 结尾。客户端保留系统令牌头，另用 `X-BKCI-AGW-TOKEN` 携带调用方令牌。
`/auth/service` 依据服务 IP 白名单放行，白名单为空时拒绝。代理把调用方令牌转为上游的 `X-DEVOPS-TOKEN`，清空原扩展头。网关再校验调用方身份和方法权限。
`backend.conf` 由多个虚拟主机共用。部署时应限定控制面来源，核对代理还原的客户端 IP，并阻止外网绕过代理直连网关端口。

| 接口 | 用途 |
| :--- | :--- |
| `POST /agents/{projectId}/{agentId}/invoke` | 同步调用 `ci.build.start`、`ci.upgrade.start`、`ci.docker_debug.start`、`ci.pipeline.exec`、`diag.*`（`timeoutMs ≤ 30000`） |
| `POST /agents/{projectId}/{agentId}/invoke:stream` | 流式调用（SSE），调用方断开时网关向端侧发 `CANCEL` |
| `POST /agents/push:batch` | 异步下发 `sys.config_update`、`sys.uninstall`，返回逐项投递结果 |
| `GET /agents/{projectId}/{agentId}/capabilities` | 获取能力 Schema（按 `registry_hash` 缓存） |
| `POST /agents/online:batch` | 批量查在线态，返回三态 `online` / `offline` / `unknown`（依赖异常） |
| `POST /admin/drain` | 运维摘流 |

### 3.5 错误码
`0` 成功 · `1001` 不在线 · `1002` 方法不存在或版本不兼容 · `1004` 调用方无权限 · `1005` 并发 / 频率超限 · `1006` 超时 · `1007` 已取消 · `1008` 结果被截断 · `1009` 平台不支持 · `1010` 槽位已满 · `1011` 幂等重复 · `1012` 指纹冲突（疑似重复安装） · `1503` 依赖异常（Redis 等不可用，结果未知） · `1500` 端侧内部错误。

### 3.6 移除备用传输

从 [Agent transport](../../src/pkg/transport/client.go)、[Gateway](../../../agent-gateway/internal/)、[OpenResty](../../../../gateway/core/backend.conf) 同步移除 `/agent-v2/session`、`/agent-v2/poll`、`/agent-v2/send` 对应的会话、长轮询、跨副本转发、重试切换、配置项、统计和测试。保留 WS 的会话、鉴权、注册、RPC 和跨副本路由。现有用户侧 WebSocket 服务、V1 的 HTTP 接口均不变。发布前先确认没有仍依赖旧长轮询路径的试点客户端。

---

## 4. 双轨与核心链路

### 4.1 协议快照和启动（R05）

| 数据 | 用途 | 更新时机 |
| --- | --- | --- |
| MySQL `T_ENVIRONMENT_THIRDPARTY_AGENT.TRANSPORT_MODE` | 最近一次成功注册的通信模式，默认 `HTTP_V1` | V1 成功 `agentStartup` 写回 `HTTP_V1`，V2 同步注册成功写 `WS_V2` |
| Redis 路由 | 查找 Agent 所在的网关副本和会话 | 注册、断线、Token 续签，见 §5.2 |
| 网关内存 | 持有当前实际连接 | 连接建立、替换与断开 |

[AgentV2ControlService](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2ControlService.kt) 沿用已有首次导入入口，单独处理 V2 注册和状态流转。模式只反映最近成功注册时使用的协议，用户无需配置。闪断和查不到连接都不改模式。V2 注册无需调用 V1 启动方法。

队列记录不绑定协议，V1 `ask` 仍能领取。调度允许短暂读到旧状态。V2 在注册后向当前网关登记空位，注册 ACK 丢失时正常重连。无需向 Dispatch 发布上线事件。

### 4.2 D3 队列快照与构建直接派发

[单机和环境池入队](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/tpaqueue/TPASingleQueueService.kt) 复用 V1 的选机、复用锁、升级检查与队列表。指定机器可能排入超过并发上限的任务，繁忙是正常结果。

```mermaid
sequenceDiagram
    participant A as Agent
    participant G as Gateway
    participant M as RabbitMQ
    participant D as Dispatch
    participant Q as 现有构建队列表
    A->>G: ci.build.wait 普通和 Docker 是否可接
    G-->>A: 确认意向
    loop 集群每两秒一次
        D->>Q: 只查 QUEUE，按项目、机器、类型分组
        D->>M: 全量快照，含空快照
        M-->>G: 每个网关接收最新一份
    end
    opt 本地会话有空位且对应类型有任务
        G->>M: 领取请求，绑定会话和任务类型
        M->>D: 领取消息可重发，消费者按机器与任务类型尝试互斥
        D->>Q: 取队首并条件认领一条
        D->>G: 内网 HTTP POST invoke，携带构建载荷和领取凭证
        G->>A: WebSocket ci.build.start
        A->>G: 可接状态若改变，先更新 WAIT
        A-->>G: BuildStartAck
        G-->>D: HTTP 响应，返回接单结果
    end
```

- [Dispatch 快照](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/DispatchV2MqConfiguration.kt) 用现有 RedisLock 按两秒时间窗口竞争发布权。生产端查询 `STATUS = QUEUE` 的全部记录，按 `PROJECT_ID, AGENT_ID, DOCKER_INFO IS NOT NULL` 分组。共享机器合并为全局 Agent ID，普通为 1，Docker 为 2，两者都有为 3。快照只有版本号和目标映射，不携带任务、凭据或项目。无需改表或新增索引。
- [Agent 空位](../../src/pkg/transport/wait.go) 沿用现有并发判断，普通任务计入预占，0 表示无限制。升级和退出时关闭接单。每次重连按当前进程状态登记，未确认每两秒重发，确认后无周期领取请求。
- [网关匹配](../../../agent-gateway/internal/session/queue.go) 只接受完整且版本更新的快照，空快照清空目标。WAIT 和快照任一先到均可，稳定满载时不再发起新的领取。快照超过 5 秒未更新时暂停新匹配。每个会话每种任务同时只保留一个有效凭证。丢通知可在下个快照重发同一凭证，换会话或撤销空位后旧凭证失效。
- [V2BuildDispatcher](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/V2BuildDispatcher.kt) 收到领取请求后，先用现有 `RedisLock` 按全局 Agent ID 和任务类型尝试加锁。相同凭证的重发、换会话和跨项目共享都竞争同一把锁，普通和 Docker 各自独立。拿不到锁直接结束本次消费，后续快照可重新匹配。持锁时每次仅取一条，由 `V2BuildDao` 按与 V1 相同的顺序取队首、条件认领。按任务项目组装负载，按注册项目复核协议与机器状态，再复核当前执行记录。仅同步调用可下发构建，网关在转发给 Agent 前一次性消费领取凭证。批量推送只允许 `sys.config_update`，Agent 也会拒绝没有请求 ID 或通过事件帧下发的构建。
- **共享撤销只影响后续入队。** 普通流水线构建（含 Docker）沿用 V1 的授权时点。项目 B 使用项目 A 的机器成功入队后，即使 A 撤销共享，该任务仍可按原分配执行，出队时不再查询 B 的共享关系。V2 仍可在撤销后按任务项目 B 获取镜像凭据并发给 A 的机器。机器删除、任务取消和改派的检查继续生效。新发起的镜像调试仍单独检查权限。
- 互斥持续到发送结果确定或完成条件回队，解锁后再做启动广播。正常一次领取增加一次加锁和一次解锁，重发竞争失败只尝试加锁。锁租约 120 秒。准备完成后若已耗时至少 60 秒，放弃发送并尝试条件回队。该检查不会主动中断正在执行的下游请求。进程异常终止时锁最多等租约到期，已认领的记录仍由原启动超时处理。未增加续租或跨进程恢复。同一条记录回队后再次派给同一台机器时，旧回执仍可能命中新认领，本期沿用原有边界。
- 新任务通常要等下一次快照，另计 SQL、MQ 和执行耗时。有积压时，释放空位或接单后仍有空位都可立即匹配。若下一次领取早于上一次解锁，通常要多等一个快照窗口。快照只表示有无任务，队列刚排空时可能多查一次空队首。满载前已送入 MQ 的重发消息可能在解锁后才到达，导致下一单被认领、准备并条件退回。Gateway 拒绝已消费的凭证，避免再次发送启动帧。
- [V2BuildService](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/V2BuildService.kt) 组装构建载荷并发送启动通知和广播，[V2DockerService](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/v2/V2DockerService.kt) 按任务项目处理镜像凭据。网关不记录任务载荷。Agent 处理永久性执行错误时沿用 `workerBuildFinish` 上报失败。
- `ACCEPTED` 表示当前进程已受理。首次受理时在锁内预占并登记，随后异步执行。Worker 可能在 ACK 到达前或之后启动。网络请求超时或 WS 会话断开不取消已接收的任务。去重与槽位见 §6.2。
- V1 在返回任务前调用启动通知，V2 等收到 `ACCEPTED` 后才调用。若任务已启动但 ACK 丢失，构建继续，Dispatch 按原排队时间回队。如果 Agent 已满载，记录可能显示排队直到完工，启动通知可能遗漏。重复投递时，同一 Agent 进程按执行键去重并返回 `ACCEPTED`。进程重启后可能重复执行。详见[独立审计 03–05](./bk-ci-agent-v2-review-followup.md#构建派发与执行)。

<a id="queue-retry"></a>

#### 3 分钟回滚与未领取队列

**快照发现未领取任务，原有启动监控处理已领取却未启动的任务。**

| 场景 | 当前状态 | 处理 |
| --- | --- | --- |
| 尚未认领、快照或领取请求丢失 | `QUEUE` | 下一轮快照重新匹配，无需等待启动超时 |
| 尚未发送、凭证过期、`BUSY` 或 `RETRY_LATER` | `RUNNING` | 条件退回原 Agent 的 `QUEUE`，保留原排队时间 |
| `/invoke` 返回 503、超时、ACK 丢失或无效 | `RUNNING` | 记录 `ERROR`，立即按原 Agent 和原时间条件回队，后续由快照和空位触发领取 |
| 收到有效 `ACCEPTED` 后进程退出，作业尚未启动 | `RUNNING` | 沿用原启动监控。新进程不接管原任务 |
| 作业已进入正常运行阶段 | 执行中 | 不因执行超过 3 或 10 分钟回退，沿用原作业超时、终止和完工逻辑 |

Dispatch 对构建投递异常记录 `ERROR`，按 `V2 build delivery failed` 检索。日志包含 Agent、构建、VM、执行次数、返回码和 HTTP 失败状态。`httpStatus=503` 表示 HTTP 503，`code=1006` 包括等待接单 ACK 超时。正常忙碌、稍后重试和失效的空位凭证不触发此告警。故障期间同一任务可能多次告警。

1. [DispatchVMStartupTaskAtom.tryFinish](../../../../backend/ci/core/process/biz-engine/src/main/kotlin/com/tencent/devops/process/engine/atom/vm/DispatchVMStartupTaskAtom.kt) 在第三方指定机器和环境池作业的启动等待阶段调用监控，设置后续检查间隔约 **3 分 30 秒**。该路径不依赖 Agent 使用 HTTP 还是 WS。
2. [ThirdPartyAgentMonitorService.tryRollBackQueue](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/ThirdPartyAgentMonitorService.kt) 核对执行次数、`RUNNING` 和 `updatedTime`，普通构建超过 **3 分钟**、Docker 超过 **10 分钟**才尝试回队。阈值并非精确定时器，实际时间取决于下一轮启动检查。它不检查 `QUEUE`，也不负责确认旧 Worker 是否存活。
3. 条件回退后由下一轮快照发现。入队、完工、回滚都无需额外派发回调，队列也无需维护逐机忙碌状态。

**MQ 路由与发布顺序**

沿用原 Direct Exchange。`.environment` 仍处理状态、指标与离线。`.snapshot` 绑定每个网关各自的临时独占队列，只保留最新一份待读快照。`.claim` 使用 Dispatch 的共享消费队列，队列名为现有 Dispatch 配置名追加 `.claim`。两类调度消息有效期 5 秒，失效后由新快照匹配。旧 `.online` 路由退出调度。

`/readyz` 继续用于连接就绪判断。运维在内网通过 `X-DEVOPS-TOKEN` 传入 admin 令牌，逐副本调用 `GET /internal/v1/admin/queue`，检查最近接收的有效快照版本 `version`、距接收时间 `ageMs` 和 `fresh`。从未收到快照时年龄为 -1，缺快照或超过 5 秒返回 HTTP 503，有效空快照也返回 200。`claimPublishErrors` 按进程累计发送报错和无绑定退回，监控其增量。配置了网关地址但缺少派发令牌的 Dispatch 实例会记录警告并禁用领取监听器的自动启动。快照新鲜不代表领取队列有消费者，仍须从 RabbitMQ 检查 `.claim` 的消费者数与积压。MQ 短停不摘除现有 WS 连接。

先部署配套的 Dispatch 和 Gateway 并核对 MQ 绑定，再放量带 WAIT 的 V2 Agent。已部署的试验版 V2 需要配套更新，旧的无凭证直接推送和不发送 WAIT 的客户端都无法走这条路径。V1 不依赖上述协议。

### 4.3 心跳、在线态和配置（R03、R04、R11、R13）

| 职责 | HTTP_V1 | WS_V2 |
| --- | --- | --- |
| 在线态 | 原有心跳超时 | Ping/Pong 管连接。注册置在线，断线宽限 60 秒后校验路由并发离线事件。保留低频在线对账，依赖异常返回 `unknown` 时跳过 |
| 构建负载 | 原心跳快照 | 注册、任务变化和默认每 60 秒的 `sys.metrics_report` 共用同一份快照，仍按 `NewHeartbeatInfo` 写现有心跳数据 |
| 机器属性 | 心跳同步 | 注册全量，运行中按变更合并 Agent、Worker、JDK、Docker 初始化文件摘要等，保留 `userProps` 和 `source`。退出原因保留到下次注册，属性未变化时跳过写库 |
| 配置 | 心跳响应 | 注册返回全量，修改即 WS 推送，下一次状态上报可纠偏 |
| 导入、删除 | 原状态流转 | 沿用导入语义。通用节点删除和专用构建机删除都在事务内标记关联 Agent 为 DELETE，提交后通知 V2 卸载并吊销会话。移出环境和撤销共享不删除机器 |
| 重复安装 | 保留现有检查 | 安装时避免复制 `.agent.properties` 里的身份。单副本指纹提示仅供辅助，跨副本互踢由运维定位，见 §11 |

**R11 的统计口径。** 普通任务在预占后即占槽，用 `preInstances` 和 `instances` 的并集，按构建键去重。预占时保存必要的任务摘要，转入运行态时既不漏计也不重复计。Docker 单独统计。注册和 metrics 分别发送 `normalTaskCount` 和 `dockerTaskCount` 全量计数。每类明细预算为 256 KiB，普通任务超出时先省去工作目录，仍超限则仅保留前十条，再超限返回空明细。精简时附 `tasksTruncated`。旧端缺少计数时从列表取值。并发上限为 0 时沿用不限并发语义。预占、启动失败、完工释放时更新快照，短时间事件可以合并。

**R13 的最小纠偏方案。** 保持 [配置推送](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2Hooks.kt) 和现有单向 metrics，不再增加 HTTP 拉取或每分钟全量响应。

1. Environment 给完整的服务端配置生成稳定摘要，覆盖并发、环境变量、网关、采集器清单地址等所有生效字段。注册和 `sys.config_update` 共用同一生成函数。摘要由服务端提供，Agent 无需跨语言重算。
2. Agent 串行应用当前会话的完整配置，成功后才在内存中记录该摘要，下一次 metrics 顺带回传。旧连接残留的更新不得覆盖新注册配置。
3. Environment 在现有 [metrics 消费逻辑](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/AgentV2ControlService.kt) 中复用已读取的机器记录和网关配置缓存，比对当前应生效的摘要。仅当不匹配时补推最新完整配置。不新增 DB 字段、单独 ACK、重试队列或逐台配置查询。
4. 即使某次配置丢失或乱序，后续正常上报也能纠正。允许短暂使用旧值，断网期间不要求同步。重连后以注册配置为准。`ignoreLocalIps` 缺省时保留本地值，显式空串才清除。网关地址变化不会主动断开已有 WS，切换入口前先安排旧连接分批断开。

<a id="upgrade-policy"></a>

### 4.4 升级、Docker 调试和 Pipeline

**V2 升级走一次 WS 直推，两版各自决定升级组件。** 只在选中机器时增加网关调用。相比「通知后再查询」，此方案省去候选机器的第二次请求，代价是后端依据上一次版本快照判断。用端侧的轻量版本核对处理快照迟到。

| 阶段 | 实施方式 |
| --- | --- |
| 首次从 V1 升到 V2 | 旧 Agent 仍由 `ask` 领取升级，复用现有下载、签名校验和升级器。原 Agent 不具备 WS 能力，必须靠随包下载的新升级器在覆盖前验证 WS，见 §7.2 |
| 产生候选 | [AgentUpgradeJob](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/AgentUpgradeJob.kt) 沿用 30 秒调度、项目优先级、路由与一份灰度预算。普通候选 V1/V2 合计受配置及每轮 500 台上限约束，沿用 [AgentScope](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/upgrade/AgentScope.kt) 的资格名单。停止普通升级时清空普通名单并停止相应推送 |
| 分协议判断 | V1 由 [UpgradeService.checkUpgradeNew](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/UpgradeService.kt) 处理轮询。V2 由 [V2UpgradePolicy](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/V2UpgradePolicy.kt) 的 `isCandidate` 判断候选资格，发送前由 `components` 使用最近注册和指标中的版本快照复核。`expected` 随指令下发，供 Agent 核对 |
| 下发 | 只对已导入、身份及项目归属正确的 V2 候选执行 `invoke ci.upgrade.start`。任务临发送时核对本轮资格、目标和暂停状态，过期指令丢弃。发送所选组件和判断时用到的本机版本摘要，不推全量名单、不向全体机器询问 |
| 接收 | 复用原升级互斥逻辑。[TryStartUpgrade](../../src/pkg/upgrade/upgrade.go) 在接收时核对所选组件版本。版本已变则跳过并更新状态，忙碌或拿不到锁返回 `BUSY_BUILDING`。锁内检查空闲并置升级中后才回 `ACCEPTED`，后续异步执行共用下载和替换逻辑，避免先答应再抢锁 |
| 结束 | 复用调度侧已有的短期「升级中」标记及 `FinishUpgrade` 清理路径。标记应在发送前按 V1 同样的组件范围设置，明确拒绝时释放，异常时沿用原到期机制。Agent 按实际结果上报，未重启的组件变化及时发一份状态，重启后以新注册为准 |

共享机器使用归属项目 `ownerProjectId` 判断升级中标记，旧响应缺少归属项目时沿用任务项目。任务载荷和凭据仍按使用项目准备。

**升级实施细节**

- **名单使用顺序**　先用 `setCanUpgradeAgents` 写入本轮 V1、V2 普通候选的合并名单。V1 由原 `ask` 领取，V2 推送前独立检查 `checkCanUpgrade`。普通名单外仅允许满足条件的强升组件。
- **R07**　属性合并复用 V1 [newHeartbeat](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/ThirdPartyAgentMgrService.kt) 的字段语义。JDK 和 Docker 初始化文件单独更新后也刷新版本快照，快照未更新前重复推送不得导致再次下载。
- **R08**　保留 V1 配额语义。配置了 Agent 总量上限且本轮有 V2 升级目标时，V2 按目标版本查询已升级数量计算预算，发送时的组件复核在 5 秒内复用该统计，过期后按需刷新。普通批次在已有总量检查基础上，先扣除本轮可能参加普通 Go 升级的 V1 候选数，排除已达标、稳定版、锁定、强升及项目不允许的机器，再限制 V2 普通 Agent 指令数。例如上限 100、已达标 99，本轮无 V1 占用时 V2 至多再推 1 台 Agent。沿用 Worker 等组件的原规则。统计与缓存延迟、上轮在途和已接收的命令仍可能影响实际数量，不增加跨轮分布式配额预留。暂停只阻止后续普通下发。
- **R16**　从 V1、V2 移除本分支新增的 `AgentUpgradeAttemptTracker` 和相关跨服务回调。忙碌、未实际开始或临时失败按原流程下一轮再评估，不设「15 分钟两次未达标则暂停」的状态机。已知不具备 WS 条件的机器在发布侧排除，避免反复下载。
- **R17**　沿用锁定、稳定版本、分组件强升、项目限制和普通名单的原有优先级。V2 不再主动询问，需从已有按组件强升名单中补充目标，按 Agent 去重后交给 V2 组件判断。普通名单为空或部分组件没有目标版本时仍保留其他组件的强升入口，补充机器沿用普通选机的区域判断。对 V2 普通候选，在占名额前尽早跳过无可升组件或已知忙碌的机器。只用已有信息筛选，不为此逐机询问或增加全量心跳查询。
- V1 由 Dispatch 的 `ThirdPartyAgentBuildRedisUtils` 写入升级标记。V2 由 Environment 在推送前通过 `AgentUpgradeMarker` 写入相同的 Redis 键，沿用原有效期和完工清理路径。Agent 端的构建与升级互斥仍是最终判断。
- 分别测试两种协议的组件选择、稳定版、强升和锁定。V2 单独覆盖首次缺失 Docker 初始化文件的推送，不周期调用 `upgradeNew`，也不把同频询问搬进 WS。

**Docker 调试和 Pipeline** 继续使用现有 WS 直推入口，复用 V1 的任务记录、执行和结果接口。镜像调试由创建记录的请求发起，在组装载荷后按使用项目复查权限和归属。准备失败只结束仍处于排队状态的本次记录，允许立即重试。已认领且调用结果不明时继续等待回调。Agent 仅在 `devops.docker.enable=true` 时接受。普通 Docker 构建保留首单初始化行为。Pipeline 远程命令保留现有开关、进程内去重、两条命令并发上限和输出限制。首批试点不依赖这项可选能力，[命令 ACK 丢失后的状态处理](bk-ci-agent-v2-review-f01-f17.md#pipeline)留待恢复使用时评估。

### 4.5 开关和版本共存

- 保留 `agent.v2.enabled` 及独立的 V2 钩子。关闭派发后 V2 机器不会自动执行 `ask`，仍在队列的任务会等待或按原规则超时。恢复派发后由下一份快照和已登记的空位重新匹配。
- 发布暂停、服务端停派、客户端回滚是三个动作。停派不能替代停止发包。人工回退 V1 后，下一次成功启动把模式写回 `HTTP_V1`。若 IP 变化且旧状态仍为 `IMPORT_OK`，V1 的重复安装保护会提前返回 `DELETE`，后续心跳可能成功却未切换协议。回退步骤见第 12 节。
- V1 的轮询、升级领取、心跳和原超时行为保留。共用函数的重构需覆盖混合环境池、指定机器、跨项目共享机器和回滚后的领取。

---

## 5. agent-gateway

### 5.1 模块

| 模块 | 第一期范围 |
| --- | --- |
| `auth` / `policy` | 首次认证、Token、吊销和调用授权。移除依赖故障时的缓存放行 |
| `conn` / `session` | WS、Ping/Pong、收发队列、注册和会话替换。删除 `longpoll` 模块 |
| `route` / `api` | Redis 路由、跨副本一跳转发、RPC、取消和流式响应 |
| `events` / `audit` / `drain` | 队列快照、领取意向、离线和状态事件，调用元数据审计，摘流与错峰重连 |

### 5.2 路由与断线清理（R03）

Environment 仅在处理 `exit_error` 时查询当前会话。若在线会话 ID 明确不同，丢弃迟到的退出原因。离线、未知、同一会话或旧消息缺少会话 ID 时保留原因，不为普通指标增加会话查询。指标与退出事件按字段更新属性，保留其他字段的数据库当前值。会话检查和数据库更新之间仍可能发生新注册，极端情况下旧退出原因可能再次显示。

Ping/Pong 能发现连接已断。如果删除 Redis 路由失败，其他副本仍可能把旧路由和存活的网关副本组合成在线状态。只在这条链路做小范围补偿。

1. 网关每次启动生成独立 `podInstanceId`，每 5 秒续租，租约有效 15 秒。Agent 路由记录副本、`sessionId` 和连接时间，注册时写入，默认每 5 分钟随 metrics 条件续期一次，保留 7 天过期上限。路由缺失或已被替换时断开原连接，依赖暂不可用则延后再查。无需按每台机器的 Ping 刷 Redis。
2. [断线回调](../../../agent-gateway/internal/conn/processor.go) 移除匹配的本地连接，按 `agentId + sessionId` 条件删除旧路由。仅当 Redis 操作报错时，暂存待删项到进程内存。条件不匹配表示路由已变化，无需重试。
3. 在 [RegisterPodLease](../../../agent-gateway/internal/route/store.go) 续租成功后重试待删除和待写入的路由，每类最多 128 条，共用最多 2 秒的时间预算。重试时继续校验原 `sessionId`。清除对应的待写路由，防止断线后的旧记录再次写入。不落盘，不新建定时任务。若新会话 B 已接管，旧会话 A 的删除不得影响 B。
4. 离线宽限期结束后检查是否已有新会话。保留 [V2OnlineReconcileJob](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/v2/V2OnlineReconcileJob.kt) 的 5 分钟批量核对和大面积异常保护。离线样本至少相隔 5 分钟，提前到达的副本不能缩短窗口，在线、未知或本批降级清除对应样本。Redis 不可用时未知状态不写成离线。该任务只校正在线态，不恢复任务、不切换协议。
5. MQ 或其他依赖不可用时沿用正常超时、错误日志和有限缓冲。Environment 事件队列最多保留 5 万条消息，按消息字段和载荷累计限 32 MiB，超限淘汰本队列最老的消息。先投递现有消息，再按批复核到期离线项，每轮最多 500 台，路由查询使用 1 秒预算。metrics 使用 5 分钟有效期，按 Gateway 入队时间扣除已等待时间，Environment 消费时再校验一次。离线和状态事件不套用此有效期。Broker 容量策略由部署侧管理。

### 5.3 容量

| 项 | 规划 |
| :--- | :--- |
| 单副本连接数 | 目标 1.5 万，告警 2 万（压测后定稿） |
| 单副本资源 | 2C / 2GB 起步 |
| 5 万台 | 4 + 1 副本 |
| 10 万台 | 8 + 2 副本 |
| 系统参数 | `ulimit -n ≥ 100k`，核对 conntrack |

### 5.4 接入与摘流

- 各 zone 在现有 OpenResty 启用 `/agent-v2/ws` Upgrade 转发，`proxy_read_timeout` 至少 120 秒，核对代理、证书、文件描述符和连接数上限。页面 WebSocket 正常不能替代构建机所在网络的验证。
- 网关摘流沿用 Consul 反注册和分批 `GOAWAY`。OpenResty reload 或异常掉线后用错峰重连限制握手和同步注册峰值，连同 Environment 实际注册 QPS 一起压测。

---

## 6. V2 Agent

### 6.1 保留的模块

| 模块 | 职责 |
| --- | --- |
| `agent`、`kernel`、`transport` | 进程启动、能力注册、WS 连接、会话内令牌、请求关联和退避。去掉本地任务数据库依赖 |
| `ci`、`job`、`job_docker` | 只适配推送、并发预占、内存去重和上报，沿用 V1 执行及清理 |
| `upgrade`、`upgrader`、`agentcli` | 复用升级执行，保留替换前自检、备份和手动回滚 |
| `component`、`components` | 保留[独立采集器](../../../../../docs/agent/third-party-collectors.md)的启动、清单、升级、监管和直接上报。WS 短断不触发采集器反复重启 |
| `cmd/daemon`、`util/process` | 保留 stderr 消费、[进程优先级和 OOM 保护](../../src/pkg/util/process/priority.go)，保留 `DEVOPS_AGENT_DISABLE_PRIORITY_BOOST`。权限不足时按现有逻辑运行，避免把控制进程的优先级带给构建 |
| `diag`、`mcp` | 现有只读工具和诊断日志独立保留，扩展能力单独排期 |

### 6.2 进程与连接的生命周期

```text
启动 Agent → 读取本地基础配置 → 建立 WS → 同步注册 → 应用全量配置 → 接单
                                  ↑                      │
                                  └──── 退避重连 ←────────┘
```

- **同一进程重连**　首次意外断连随机等待 1–10 秒，后续指数退避至 30 秒，遵守 `Retry-After` 和 `GOAWAY` 窗口。连续 503 时取服务端要求与本地退避下限中的较大值再加抖动。服务端指定 3 秒时，首次等待 3–5 秒，连续失败后等待 15–30 秒。连接只持有通信状态，已接单的任务、并发槽位和去重集合属于 Agent 进程。重新注册携带当前快照。
- **构建去重**　按 `(buildId, vmSeqId, executeCount)` 识别一次执行。从预占到完工上报结束，同键重复下发只答复已受理。已启动或启动结果不明的任务再保留 15 分钟内存记录，不占槽位。Agent 重启清空记录。Pipeline 保留原进程内去重。
- **明确未启动**　普通 Worker 进程启动前失败、Docker 在调用 `StartContainer` 前失败，完成本次上报尝试后即删除去重记录。若回执丢失，由原启动监控回队重派，Agent 不主动重试。已调用 `StartContainer` 后即使报错也保留保护。`BUSY` 或拒绝不留下成功标记。
- **新进程启动**　读取 `.agent.properties` 等已有本地配置，任务表和去重集合为空。没有上次运行的本地状态库也能正常接单。服务端按 §4.2 重新派发时作为一次新请求处理。
- **正常退出和升级**　沿用 V1 空闲检查和正常清理，主动升级不抢占在跑任务。意外重启后不接管也不主动终止遗留进程，允许旧任务影响资源和工作目录，见 §11。

### 6.3 能力接口

```go
package kernel

// CapabilityMeta 是能力的自描述信息，调用方据此自动生成工具定义。
type CapabilityMeta struct {
	Name         string        // 例如 diag.docker_env
	Version      string        // 语义化版本
	Description  string        // 适用场景与返回内容说明
	InputSchema  []byte        // JSON Schema
	OutputSchema []byte        // JSON Schema
	ReadOnly     bool          // 本期诊断类全部为 true
	Platforms    []string      // 不支持的平台不注册
	MaxTimeout   time.Duration // 端侧硬上限
	MaxConc      int           // 单能力并发上限
	OutputBudget int           // 默认输出字节数，超出返回游标
}

type Handler interface {
	Meta() CapabilityMeta
	// Handle 必须遵守 ctx 的截止时间和取消，stream 不为 nil 时可分片输出
	Handle(ctx context.Context, req Request, stream StreamWriter) (Result, error)
}
```

### 6.4 诊断工具（保留已有能力，扩展另行排期）

共享机器首批保持 `DEVOPS_AGENT_ENABLE_MCP` 关闭并停用可选远程诊断入口。启用前需确认按使用项目、构建与用户鉴权，回环地址不能隔离同机不同账户。Linux 的独立 Worker 账户须使用隔离的主组，主配置按 `0640` 保存，同账户和备份按 `0600` 保存。检查父目录权限、旧日志和 Windows ACL。

全部只读、端侧脱敏，默认输出 32KB（可游标续读），硬上限 256KB，单机诊断并发 ≤ 2。

| 能力 | 输入 | 输出 | 平台差异 |
| :--- | :--- | :--- | :--- |
| `diag.agent_logs` | `level`, `keyword`, `since_minutes`, `cursor` | 匹配日志行 + 最近连接 / 错误摘要 | 全平台 |
| `diag.build_logs` | `build_id`, `vm_seq_id`, `cursor` | 按构建和 VM 匹配日志，每次至多取 8 个文件的末尾各 128 KiB，另带最近退出错误 | 全平台 |
| `diag.running_builds` | — | 在跑构建、PID、时长、进程树资源（迁移自 `mcp/tools.go`） | 全平台 |
| `diag.host_health` | `check_gateway` | 磁盘 / inode、可写性、DNS/TCP/TLS/代理、证书、时钟偏移（复用 `agentcli/diagnose.go`） | OOM 记录仅 Linux |
| `diag.docker_env` | `container_id?`, `check_network` | 守护进程版本和驱动、网络与路由、磁盘用量、容器状态、退出码及 OOM 标记。排除原始容器环境、启动命令和 `daemon.json` | macOS / Windows 返回可获取部分 |
| `diag.snapshots` | `build_id?`, `limit` | FlightRecorder 失败快照 | 全平台 |

**FlightRecorder** 只在基础设施类失败时触发（`exiterror` 枚举、Docker 启动失败、worker 拉起失败），用户脚本 `exit != 0` 不触发，每分钟最多 3 次，单次采集 < 1s，单份 ≤ 100KB，保留 20 份或 24h，目录权限 0700，文件权限 0600。

### 6.5 插件宿主（M3）
泛化现有 `pkg/component`（已具备 manifest 下载、sha256 校验、原子替换、`.previous` 回滚、suture 监管）。
- **常驻型组件**（如 collector）只用宿主的下载、校验、升级回滚、监管能力。
- **工具型插件**用 MCP stdio 最小子集（`initialize` / `tools/list` / `tools/call`，固定版本），由宿主注册为 Kernel 的 Handler，宿主容忍插件 stdout 的非 JSON-RPC 行并接管 stderr，长流式输出仍在 Agent 进程内实现。

### 6.6 本地 MCP
`pkg/mcp` 不再单独维护工具，改为能力注册表的本地前端，只暴露只读能力，监听 127.0.0.1，默认关闭。

---

## 7. 故障处理和升级发布

### 7.1 后台故障按普通网络错误处理

| 情况 | 一期行为 |
| --- | --- |
| 首次启动、注册服务不可用 | 本次失败，按连接退避重试。没有完整配置时不接单 |
| Gateway 不可用 | WS 断开后重连。已经在跑的 Worker 尽量继续，依赖后台的操作可以正常超时或失败 |
| Dispatch 或 Environment 暂停，WS 仍正常 | 请求按各自超时返回，保留连接。后台恢复后继续处理新任务，无需人为触发重启 |
| 结果上报失败 | 沿用 V1 结果路径和原有请求级错误处理。允许丢失，不为离线补报建立本地持久队列 |
| Agent 或机器重启 | 历史任务不恢复、不重发。后台沿用启动监控和作业超时 |

### 7.2 WS 可用性是升级前提（R02、R06）

1. **先验证部署。** 设置 `AGW_CONSUL_ADDR` 后，网关内建 Consul 注册使用 `/readyz` 检查必要配置与本副本的 Redis 租约。`/healthz` 继续检查存活及摘流状态。两个探针均不验证 MQ 绑定和实际业务链路。在目标网络验证真实 `/agent-v2/ws` 鉴权握手、试点机 `sys.register`、配置变更、跨副本派单、Worker 完工和断线重连。网关未部署、代理不支持或证书不匹配的环境继续发布 V1，不进入 V2 升级名单。
2. **再验证单机。** 下载并完成现有平台的签名检查后，在覆盖前执行候选二进制 `self-check`。保留子进程 12 秒硬超时及 10 秒网络预算，使用真实配置、证书和代理。[Probe](../../src/pkg/transport/client.go) 必须成功完成 WS 鉴权握手，HTTP session 成功不能放行。探测后立即断开，不注册、不写路由、不挤掉现有连接。
3. **验证从旧版升级。** V1 代码没有新增的探测逻辑，必须确认 [Linux](../../src/pkg/upgrader/upgrader_linux.go)、[macOS](../../src/pkg/upgrader/upgrader_darwin.go)、[Windows](../../src/pkg/upgrader/upgrader_win.go) 实际下载执行的新升级器都在覆盖前做自检。失败保留原二进制，旧版本继续服务或由 daemon 重新拉起。若本机 WS 确认不通，用原锁定或项目策略将其排除，避免反复尝试。
4. **新装直接使用 V2。** [DownloadAgentInstallService](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/DownloadAgentInstallService.kt) 从 `agent-package/upgrade` 取二进制。具备 WS 条件的部署发布 V2 后，所有新安装直接使用 V2，随新增机器逐步扩大覆盖。灰度名单仅控制存量升级，暂停升级不会切换新装版本。没有 WS 的独立部署继续发布 V1。
5. **回退。** [升级器](../../src/pkg/upgrader/safety.go) 保留 `devopsAgent.previous`，必要时按已有 `rollback` 或重装流程人工回到可用版本。备份可能也是 V2，人工回 V1 前先核实版本。若运行中 IP 发生变化，旧启动检查可能因 `startRemoteIp` 不匹配而拒绝注册。先排除重复安装，必要时按既有流程重新登记。回退完成需确认 `HTTP_V1`、`ask` 领单与完工。不增加 daemon 观察期或自动回退。

### 7.3 放量与暂停

先开通后台与 WS 入口，再用内部项目验证实际安装方式和操作系统，之后沿用原项目、名单和升级数量配置逐批放量。观察 WS 注册、首单、任务启动、升级失败以及后台负载。异常时先停止新装切换和后续升级，保留已有连接服务。无需新做自动分桶、失败计数或全网故障恢复系统。

---

## 8. 安全
1. **诊断能力只读**　不提供通用 shell 和任意路径读取，路径参数做白名单根目录校验并防软链接逃逸。
2. **调用方限制**　网关按服务令牌绑定的身份限制可调方法（dispatch 只能调构建和调试派发，environment 只能调配置、升级、Pipeline、卸载，诊断类调用方只能调 `diag.*`）。
3. **端侧脱敏**　`diag/redact.go` 覆盖 `secretKey`、Docker 凭证、`Authorization` / `Token` / `Password` / `Secret` 键值、URL 中的账号密码、常见云厂商 AK，配独立单测语料。
4. **审计**　网关记录调用元数据（trace_id、caller、operator、agent、method、耗时、结果大小），端侧写 `logs/audit.log`（保留 7 天），机器主人可自行核对。
5. **资源保护**　诊断降低进程优先级、遵守 deadline、不递归扫描大目录。
6. **升级包签名**　V2 升级包需通过老 Agent 现有的 `verifyUpgradeBinaries`（Windows 证书 / macOS Team ID，Linux 当前未校验）。
7. **威胁模型边界**　构建脚本冒充本机 Agent 不在防护范围（与 V1 相同），防护重点是网络侧窃取与跨机冒用。

---

## 9. 后续演进（本期不做，协议已预留）

| 能力 | 要点 |
| :--- | :--- |
| **AI 接入** | 新增 AI Bridge，按能力 Schema 自动生成 AI Tool，接入权限中心校验发起人对节点的权限，构建日志等内容按不可信数据处理 |
| **变更类能力与审批** | 引入能力等级（只读 / 受限操作 / 变更执行）、机器本地等级上限（云端只能调低）、一次性授权审批 |
| **文件下发** `file.*` | 控制面下发签名任务，数据面直连 fileGateway 分片下载 + 校验 + 原子落盘，本地记录 `task_id` 保证幂等 |
| **云桌面隧道** `tunnel.*` | 每个会话单独建 WS 连到独立的 tunnel-relay，不占控制面连接 |
| **User Session Agent** | 登录态轻量进程，经本地 IPC 连到 Agent，解决 Windows Session 0 与 macOS GUI 限制 |
| **端侧 AI / 热更新探针** | 基于 §6.5 的工具型插件宿主 |

---

<a id="phase-one"></a>

## 10. 实施顺序和验收

R 编号对应本轮分支评审。§10.2 是回归范围，§10.4 单独列出已验证的场景和验证条件。

### 10.1 第一阶段改动清单

| 顺序 | 保留和调整 | 同步清理 |
| --- | --- | --- |
| 1 · WS 接入和发包 | §3、§5、§7。先切自检及发布条件，验证成功注册和路由删除 | Agent、Gateway、OpenResty 的长轮询及降级配置，缓存身份放行、空配置注册、上线事件补注册 |
| 2 · 端侧任务状态 | [接单处理](../../src/pkg/ci/handlers.go)、[并发预占](../../src/pkg/job/v2_bridge.go) 先改为纯内存，构建和 Pipeline 都要能在无本地库时运行 | 启动接管、`ResumeBuildV2`、`BindWorker`、跨进程幂等、PID 和容器身份落盘。业务执行仍保留内存中的 PID 和容器信息 |
| 3 · 事件和配置 | [启动入口](../../src/pkg/agent/agent.go)、[状态上报](../../src/pkg/transport/client.go) 恢复 V1 结果语义，增加 R11 统一快照和 R13 摘要纠偏 | `LoadLKG/SaveLKG`、`SetFinishRetryHook`、`flushOutbox`、Pipeline / 升级 / 退出等落盘路径。调用方切完后移除 `localstate` 和无其他引用的 bbolt 依赖。旧库忽略，不扫描回放 |
| 4 · 队列触发 | 保留直接派发、条件认领、未确认接单回队、原启动超时回滚、空位和队列快照匹配 | 清理 Dispatch 对全量周期 metrics 的消费和关联查询，移除依赖跨进程幂等的逻辑及测试假设 |
| 5 · 升级 | §4.4。统一候选预算及组件判断，只对选中 V2 做 WS 直推。保留既有升级中标记、执行和完成回调 | 重复组装升级策略、`AgentUpgradeAttemptTracker`、对 V1 新增的追踪回调和相关服务接口 |
| 6 · 兼容及发布 | 独立采集器、优先级、stderr、只读诊断和原有 CLI 单独回归。R01 / R04 仅在相应实现位置补限制说明 | 清理过时的开关、协议注释、测试、部署样例和监控指标。确认测试环境中没有依赖被移除路径的机器 |

### 10.2 回归场景

| 场景 | 验收结果 |
| --- | --- |
| 新装与存量灰度 | 发布 V2 后，在存量普通升级名单外新装，验证 V2 注册、接收配置和首单。已有 V1 机器继续按原升级策略执行 |
| WS 被拦、HTTP 可用，或完全没有网关 | V1 升级前自检失败且原文件可用。V2 无长轮询流量 |
| 注册失败，随后恢复（R05） | 无成功 ACK、无新接单。恢复后正常重试得到全量配置和模式快照。人工回到 V1 后由 V1 启动写回 |
| 断线时 Redis 删除失败（R03） | 恢复后旧路由被清理。若另一副本已接管，旧删除不会误删新会话 |
| 构建中断开 WS，随后重连 | 原任务继续、快照含已有任务、同一执行键重复推送只启动一次。新执行次数可独立运行 |
| 同一机器混合并发 | 普通与 Docker 任务分别按上限接单。并发推送同一任务只预占一次。跨项目派发按机器归属路由，载荷保持原构建项目 |
| 重启 Agent，有旧 Worker / Docker（R09、R10、R23） | 从零槽位占用开始，无存活探测、重新等待、代报旧任务失败或旧回执补发。验证不依赖可写任务数据库 |
| 指定机器排满、丢掉唤醒事件 | 满载期间不重复领取，释放槽位或下一轮快照能重新派发。仅 `QUEUE` 的记录不会被启动回滚命中 |
| 投递异常后恢复 | 连续 503、丢失接单 ACK、无效应答均记录 `ERROR` 并按原时间回队。故障解除后从原队首继续，同一进程重复接单不再启动 Worker |
| 已确认接单但没有启动 | 普通超过 3 分钟、Docker 超过 10 分钟且仍在等待启动时才由原监控回退。取消、改派、执行次数变化和正常长任务不被该次回退覆盖 |
| 明确未启动且完工回执丢失 | 模拟 Docker 凭据错误和完工接口 503，同键在 15 分钟内重派可以再次预占。模拟 Docker 启动命令报错时仍应去重 |
| 慢启动和重连（R11） | 最后一个槽位从预占到启动始终计 1，失败或结束后归零。普通 / Docker 分开，覆盖上限为 0 |
| 配置推送丢失、乱序、连续修改（R13） | 后续 metrics 发现差异并补推最新配置。摘要相同无额外调用。修改并发、环境变量、网关、采集器清单均验证 |
| 混合版本升级（R07、R08、R16、R17） | 对比 V1 决策。测 JDK / Docker 单独升级、锁定与强升、剩一个名额、暂停、构建抢先、候选首批全忙。忙碌跳过不记失败，未入选的 V2 机器无升级查询或推送 |
| 后台中断再恢复 | 不增加持久化积压。能连时正常注册和接新单，允许断线期间业务请求超时、结果丢失 |
| 独立监控和进程 | 验证采集器异常不阻断接单，WS 重连不重复拉起采集器。覆盖无提权权限、禁用开关、Worker 优先级和 stderr 大量输出 |

### 10.3 负载验收与后续里程碑

- 先在相同机器数和作业量下对比 V1 与 V2。分别测空闲、批量入队、升级窗口、网关发布重连。记录每类 HTTP QPS、WS 帧量、网关连接和内存、注册耗时、Dispatch / Environment CPU 与 RPC、DB 扫描及写入、Redis 调用、MQ 吞吐和积压、入队至启动延迟。
- 单独验证空闲 V2 不触发逐台领取、无更新时没有升级指令和配置补推、通过 MQ 投递量确认 Dispatch 领取队列仅收到匹配请求，Environment 仍能正常接收周期 metrics。与 §1.1 的估算对照，区分稳定流量和重连、批次峰值。
- 先做小规模内部灰度。按规划逐步压测至 5 万连接，10 万作为容量余量验证。已存在的诊断能力另行回归，M2 诊断增强、M3 插件宿主及 §9 的能力独立排期。

### 10.4 D3 专项验证（2026-12-13）

- 本地 MySQL 5.7 用临时表模拟 100002 条 `QUEUE`、10002 台不同目标。现有 DAO 分组并合并普通和 Docker，排除非排队记录。一次预热后连续三次查询及合并分别耗时 356、335、343 毫秒。五路并发调用使用实际 Redis 锁，同一窗口只有一份快照，下一轮空快照能被 Spring 发布。临时表省略无关列，不能推断线上高峰耗时。
- 本地 RabbitMQ 向两个 Gateway 广播 10 万个合成目标，使用模拟 WS 客户端验证类型、跨副本调用、空快照、旧快照和凭证重放。另测 5 万内存会话中 1 万台满载且积压，100 轮匹配平均约 1.1 毫秒，未产生领取请求。此项不含 JSON 解码及 MQ 时间。
- 单独运行 Agent 传输层，使用本地 WS 服务和模拟接单处理器，覆盖 WAIT 丢 ACK 重发、预占最后一个槽位先撤销 WAIT 再应答、重连保留本进程预占及释放空位。以上未串联真实 Worker 或 Docker 执行。
- 用本地 MySQL 5.7、Redis、RabbitMQ、Spring 消费器、两台 Gateway 和一个单槽模拟 WS Agent 串联验证。每组两条 Docker 记录，延迟队首准备 2、3.8、4、8 秒。四组均按入队顺序下发，释放空位前，第二单仍为 `QUEUE`。凭据准备与归属检查使用模拟实现，未执行真实容器。另测准备被中断、准备耗时 61 秒，两次均退回队列，后者未调用 Gateway。
- RabbitMQ 取消领取绑定后能观察到退回计数增长。停止发布快照超过 5 秒后状态过期，重新发布空快照后恢复。保留绑定但无消费者时，消息可入队且快照仍新鲜。
- 服务层回退测试覆盖同 IP、换 IP 仍在线及换 IP 已离线三种情况。没有执行安装包替换。
- Dispatch 467 项、Environment 260 项通过，含本地 MySQL 5.7 用例。Gateway 23 项、协议 1 项通过。Agent 默认、out 和 race 各 291 项通过、5 项跳过，Go 按顶层测试统计。Linux 和 Windows amd64 的受影响 Agent 包已交叉编译。

### 10.5 r11 历史验证记录（2026-12-13）

以下结果早于 D3，不能替代 r12 的调度验收。

本轮使用本地 `origin/master`（`36b08dbbe88`）编译 V1，用本分支工作区编译 V2。Podman 使用 Linux ARM64、双 Gateway、OpenResty、Dispatch、Environment、MySQL 5.7、Redis 和 RabbitMQ。普通构建运行真实 Worker JAR 和 Shell，Process、日志等外围接口由本地测试服务模拟。以下是本机观测值。

| 验证范围 | 结果 |
| --- | --- |
| 空闲流量 | 单独观察两台 V2 达 70 秒，代理记录到 0 个业务 HTTP 请求，MQ 收到两条指标消息，均走 `.environment`。加入一台 V1 后再观察 70 秒，V1 发出 14 次 `ask`，V2 没有新增 `ask` 或长轮询 |
| 配置纠偏 | 对一台机器注入不带摘要的配置变更。随后收到一次 `push:batch`，下一次上报带有新摘要。稳定窗口无补推。旧 MQ 绑定仍存在时，指标也没有投到 Dispatch 的新路由 |
| 构建与重连 | 限制为 1 个普通槽位时，第二个任务保持排队，首个完工后第二个完成，两者各启动一次。并发重复派发和执行期间网关重启没有多启 Worker。Agent 在执行中重启后无历史占用、无接管和代报完工 |
| 故障与升级 | 暂停 Environment 并重启两个网关时，没有成功注册，Agent 进程继续运行，恢复后两台都重新注册。旧长轮询端点不可用。Linux 实测候选文件损坏或 WS 不通时保留原文件，正常时完成替换、备份、手工回滚和 daemon 拉起 |
| 控制面短时并发 | 交替请求两个真实网关上的两台 Agent。4 并发与 12 并发各 500 次 `sys.describe`，均成功，P95 分别为 4.10 和 6.31 毫秒。该请求是只读 RPC，不能折算成构建吞吐 |
| 网关连接压测 | 本地回环 WS，真实网关处理帧，模拟身份校验和初始配置，路由和事件在内存中。按收到成功注册 ACK 计，5,000 条连接在 14.33 秒内建立，保持 45 秒，结束时 5,000 条仍在线，失败及 GOAWAY 均为 0。握手到注册 ACK 的 P50 / P95 / P99 为 1.29 / 2.14 / 3.11 毫秒 |
| 自动化回归 | Go 五个模块执行 `go test -race ./...` 和 `go vet ./...`，含 Redis 路由实测。Environment 236 项、Dispatch 442 项全部通过，含独立 MySQL 5.7 的 14 项。Linux 普通及提权进程、采集器、升级器和传输测试通过。Windows 完成交叉编译 |

**验证边界**　测试代理启动时静态解析上游，Podman 更换网关 IP 后需要重载本地 OpenResty。生产部署须核对服务发现。测试集群的公共服务注册逻辑在返回空地址列表时触发过 Redis 空集合错误，本轮未修改该公共模块。Docker 仅覆盖无运行时的失败路径和槽位释放。真实容器成功构建、实际区域代理与证书、Windows 和 macOS 实机升级、完整的 3 / 10 分钟超时窗口、五万台规模的后台全链路及生产灰度仍需验证。

---

## 11. 接受的风险与处理边界

| 风险 | 本期处理 |
| --- | --- |
| 旧 Agent 的迟到回执影响改派后的任务（R01） | 历史问题，本期仅在 [完工处理](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/ThirdPartyAgentService.kt) 注释限制，后续再评估终态归属校验 |
| 多台机器共享身份（R04） | 安装侧避免复用身份，在 [单副本检测处](../../../agent-gateway/internal/session/manager.go) 注释局限。冲突人工排查，暂不做跨副本仲裁 |
| 重启后旧进程仍在运行 | 接受任务中断、资源超用、工作目录冲突、迟到回执和重派重复执行的可能性。正常升级仍等空闲 |
| 队列、配置、协议及版本信息有时差 | 允许短暂误判，靠正常注册、状态上报、队列事件和已有超时处理，不保证故障期间全部任务可恢复 |
| 队首持续失败或漏掉一次唤醒 | 保持同机同类型 FIFO，沿用队列快照和启动超时。永久错误人工排查，不自动跳单，不新增派发轮次 |
| 变更网关地址后原 WS 仍健康 | 新地址在下一次拨号生效。若旧入口有下线期限，运维分批断开旧连接 |
| 大面积离线 | 定时对账时，在线基数至少 10 台且本轮拟离线比例超过 20% 会跳过该批并告警，人工核实。60 秒断连宽限后的单机事件逐台复核，不经过这个比例判断。发布分批摘流，观察单查和离线写入速率 |
| WS 条件在升级后改变 | 只重连 WS。持续无法连接时修复网络或人工回滚，无法在 V2 内自动切换传输 |
| 后台不可用时回执丢失 | 接受现有超时或人工处理，后续若有明确需求再单独评估可靠结果上报 |

---

## 12. 上线前核对

- **网络与容量**　逐个目标区域核对真实构建机到 `/agent-v2/ws` 的代理、证书、握手和注册结果。确认 OpenResty reload 频率、连接数、文件描述符和网关副本配置。
- **服务与数据**　确认 `transport_mode` 迁移、V1 默认值、Gateway 服务发现、分服务凭据、吊销和密钥轮换。验证 Dispatch 和 Environment 对升级标记的可见性。关注既有 Redis、MQ、DB 的增量负载。
- **共享机器**　分别验收直接共享、环境共享和组授权。撤销共享前已入队的构建可继续执行，后续新任务不能再凭已撤销的授权入队。
- **调度可用性**　核对所有 Dispatch 使用相同锁库和前缀，核对 MQ 的 vhost、exchange、各副本 `.snapshot` 绑定与共享 `.claim` 队列。放量前逐副本检查 `/internal/v1/admin/queue` 的版本持续前进，发布报错计数无增长，领取队列有消费者且无持续积压。用真实 Agent 验证跨网关普通和 Docker 首单、完工、重新接单。任一检查失败时暂停放量。
- **日志访问**　Linux 和 macOS 的 daemon 仅记录退出错误和 stderr 字节数。原始输出可能含敏感信息，独立滚动文件仅限所属用户读写，无法限制权限时只排空管道。检查旧备份和日志目录权限、Windows ACL，限制转存范围，分享前先脱敏。
- **制品与回退**　核对默认新装包、升级包和配套升级器版本，记录未开通环境的 V1 制品来源、试点范围、暂停方式及人工回退步骤。开源或私有化部署没有网关时保留 V1。
- **执行 V1 回退**　暂停目标机器升级并排空作业，排除重复安装，停掉旧 Agent 和自动拉起它的服务。确认旧连接已释放，若机器 IP 变化，等后台确认离线再启动已验证的 V1 包。检查 `agentStartup` 返回值、`TRANSPORT_MODE=HTTP_V1`、首次 `ask` 和实际首单。若返回 `DELETE` 或协议未切换，先查重复安装和离线状态，必要时按已有流程重新登记，不能仅凭心跳判断成功。
- **存量机器监控**　V2 启动时始终运行独立采集器监管。抽取旧配置曾关闭采集且未安装 `devopsCollector` 的 V1 机器，升级后验证注册配置中的[网关清单](../../../../../docs/agent/collector-release.md#网关配置清单地址)能补装对应平台制品，并检查首次指标上报。保留旧清单可选的摘要和大小校验。
