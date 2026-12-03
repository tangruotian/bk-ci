# BK-CI Agent V2 架构设计（RFC）

> **文档状态**：r10 定稿基线（单一活文档，持续迭代）。本版按**理想情况**把方案写完整，待确认事项集中列在 §12。
> **规模基线**：当前在线约 **3 万台**，预计 2~3 年内达到 **5 万+**，按 **10 万台**留余量设计。
> **范围**：本设计**只覆盖 V2**。V1 代码冻结，V1 的补丁、存量问题等善后由 V1 负责人另行处理。
> **核心策略**：新老双轨、互不影响。老机器保持现有 HTTP 轮询不变；**新装机器默认装 V2**，存量机器由负责人按节奏慢慢推升级。V2 二进制只含 V2：纯 V2 协议 + 服务端直接派发 + 端侧能力平台。
> **韧性底线**：后台崩了 Agent 不能崩、在跑构建不中断；代理拦截 WS 自动切长轮询；升级靠**替换前冒烟自检 + `.previous` 手动回滚 + 小批次慢推**控风险，**不动 `cmd/daemon`**（§7）。

---

## 变更记录

| 版本 | 核心修订内容 |
| :--- | :--- |
| r1~r3 | 提出 Go `agent-gateway` 长连接、Agent 微内核与端侧诊断能力；对照源码确定单 WS 帧（去掉 yamux）、Ed25519 Session Token、网关对内 HTTP/JSON、路由零周期写与 `podInstanceId`、跨 Pod 防假离线 |
| r4 | 确立「老 HTTP_V1 / 新 WS_V2」长期双轨，V2 全量直接派发，新增 `transport_mode` 与三层补推 |
| r5~r6 | 新二进制只含 V2；新增逃生设计（静态稳定性、长轮询）；派发改为「CAS 认领 → 推送 → 失败回退」；`busy_hint`、条件 SQL 回退、导入流程、重复安装检测 |
| r7~r8 | 升级失败防循环、在线态定期对账、verify 降级校验；V1 直接升级到 V2；核实服务端升级文件全局只有一份 |
| r9 | 复用现有域名（OpenResty `/agent-v2/`）、集中部署一套网关、新装默认 V2；AI 接入与变更类审批移出本期；修复在线态三态对账、降级注册 Ack、永久构建错误走 `workerBuildFinish` |
| **r10** | **大幅精简端侧逃生复杂度，定稿可实施**：<br>1. 砍掉 `cmd/daemon` 改造、观察期自动回滚 V1、升级器 60s/5m 两次 daemon 看护、以及 `rescue.json` 带外救援（`cmd/daemon` 保持原样 0 改动，不做自动回退 V1）<br>2. 替换为极简升级安全阀：`upgrader` 覆盖前执行 `devopsAgent.new self-check` 冒烟自检（网络探测 10s，进程硬超时 12s，Windows `HideWindow`）+ 顺手备份 `devopsAgent.previous` 供手动 `rollback` 自救（§7.3）<br>3. 补齐 2 处实现细节：长轮询 `POST /agent-v2/session` 直接返回 `sessionToken` 避免首帧无 Token（§3.6）；非 `GOAWAY` 意外断连首次重连抖动拉宽至 `1s~10s` 削平 OpenResty reload 尖峰（§5.4 & §6.2） |

---

## 1. 背景与目标

### 1.1 现状
- Agent 每 5s 调一次 `doAsk`（`pkg/agent/agent.go`），dispatch 在 `ThirdPartyAgentService.ask` 中并发拆成 heartbeat / build / upgrade / pipeline / dockerDebug 五路子任务，其中 heartbeat、pipeline 还会跨服务调用 environment。
- **云端无法主动联系 Agent**：构建要等下一次轮询才能领取，配置变更有延迟，升级节奏无法由服务端精确控制，排障时拿不到端侧现场。
- 按现有模式，ask QPS 随台数线性增长：3 万台约 6,000 QPS，5 万台约 1 万，10 万台约 2 万。目前后台能承受，但不是长期方案。

### 1.2 目标
1. **反向通道 + 直接派发**：构建、Docker 调试、升级、配置、Pipeline 由服务端秒级推送到端侧，并保证不丢单、不重跑。
2. **端侧能力平台**：提供带 Schema 的只读诊断工具（`diag.*`）和对内调用接口，后续 AI 或运维工具可直接接入。
3. **后台负载与台数脱钩**：V2 机器不再轮询，后台减负随 V2 覆盖率自然兑现。
4. **扩展底座**：文件下发、端侧插件、云桌面隧道后续都挂在同一内核和协议上。
5. **高韧性运行**：任何后台组件故障都不导致 Agent 崩溃或在跑构建中断；代理拦截 WS 自动切长轮询；升级前冒烟自检 + 分批慢推控制发布风险。

### 1.3 非目标
- **不改老 Agent 与老 HTTP 链路**：`doAsk`、`startBuild`、`startDockerDebug`、`getPipelines`、老心跳与 50s 判离线保持原样。
- **不改 `cmd/daemon`**：不做 daemon 观察期自动回滚 V1，不做带外 `rescue.json`；老机器单向按节奏升级至 V2，极端情况靠手动 `rollback` / `reinstall` 处理。
- **不维护 V1 代码**：V1 善后不在本设计范围。
- **不重写执行层**：`job` / `job_docker` / `upgrade` / `pipeline` / `imagedebug` 与 Worker（`worker-agent.jar`）的通信机制全部复用。
- **本期不做 AI 接入**：AI Bridge、权限中心对接、审批流、Level ≥ 1 的变更类能力放到后续（§9）。
- **不新增域名与入口**：复用现有网关域名。

---

## 2. 总体架构

### 2.1 拓扑

```mermaid
flowchart TB
    subgraph OldHost["老构建机（HTTP_V1，代码不动）"]
        OLD["老 Agent（5s doAsk 轮询）"]
    end

    subgraph NewHost["新构建机（WS_V2）"]
        DAEMON["daemon（保持现状，不改）"]
        subgraph AG["V2 Agent 进程"]
            K["Kernel: Transport(WSS / 长轮询) + Capability Registry + Supervisor + 本地状态"]
            BIZ["业务执行（复用）: job / docker / upgrade / pipeline / imagedebug"]
            DIAG["诊断工具: diag.* + FlightRecorder"]
        end
        DAEMON --> AG
        K <--> BIZ
        K <--> DIAG
    end

    subgraph Edge["接入层（复用现有域名）"]
        OR["现有 OpenResty（各 zone）<br/>老 HTTP 路径不变 + 新增 /agent-v2/ 路径"]
        GW["agent-gateway（Go，集中部署一套，多副本；无 DB）"]
    end

    subgraph Infra["现有中间件"]
        REDIS["Redis: 路由 / 副本存活 / 吊销表 / verify 缓存"]
        MQ["RabbitMQ: 上下线事件"]
        CONSUL["Consul"]
    end

    subgraph Biz["现有 Kotlin 服务（按 transport_mode 双轨分流）"]
        DISP["dispatch: V1 走 ask 认领 / V2 走直接派发 + 补推"]
        ENV["environment: V1 走 50s 心跳 / V2 走在线态事件 + 对账 + 推送"]
    end

    OLD -- "老 HTTP doAsk（不变）" --> OR --> DISP
    K -- "WSS 或 HTTP 长轮询（/agent-v2/，支持代理与 .cert）" --> OR --> GW
    GW <--> REDIS
    GW --> MQ
    GW --> CONSUL
    MQ --> ENV
    MQ --> DISP
    DISP -- "HTTP invoke（ci.build.start / ci.docker_debug.start）" --> GW
    ENV -- "HTTP verify / push（配置 / 升级 / Pipeline / 卸载）" --> GW
```

### 2.2 核心原则
1. **双轨隔离**：以持久化字段 `transport_mode`（`HTTP_V1` / `WS_V2`）为唯一分流依据。两类机器共享业务表和环境调度策略，可在同一环境池内混跑。
2. **复用底表 + 直接派发 + 补推**：继续以 `T_DISPATCH_THIRDPARTY_AGENT_BUILD` 等表为状态机，V2 改为服务端推送 + 端侧 ACK + 事件驱动补推。大文件（升级包、日志归档）仍走现有 HTTP / fileGateway，不进长连接。
3. **薄网关**：`agent-gateway` 不连 DB、不写业务逻辑，只做连接、鉴权、路由、转发，很少发版，发版时用 `GOAWAY` 错峰摘流。
4. **能力自描述**：端侧所有能力注册到同一份带 JSON Schema 的 Registry，调用方据此自动生成工具定义，新增能力后台零改动。
5. **简单可靠的韧性**：控制面挂了数据面照跑；WS 不通走长轮询；不动 `daemon`，升级靠替换前自检 + `.previous` 手动回滚 + 分批慢推控风险（§7）。

### 2.3 关键决策一览

| 决策 | 结论 | 理由 |
| :--- | :--- | :--- |
| 接入入口 | **复用现有域名**，OpenResty 新增 `/agent-v2/` | 客户网络的代理、防火墙白名单不用改；OpenResty reload 的影响由错峰重连兜住（§5.4） |
| 网关部署 | 集中部署一套，多副本 | 只有一个后台；副本数按连接数规划（§5.3） |
| 多路复用 | 不用 yamux，每条 WS 消息一个 Envelope | WS 本身已分帧；yamux 解决不了 TCP 队头阻塞 |
| 鉴权 | 首次握手用现有 secret 头，之后用网关签发的 Token | 重连不回源；DB 中 secret 为加密存储，网关不持有明文 |
| 对内接口 | HTTP/JSON + SSE | 后台无 gRPC 技术栈，沿用 Feign + Consul |
| WS 被拦截 | 同一协议走 HTTP 长轮询 | 不需要退回 V1 |
| WS 库 | 复用已有依赖 `gorilla/websocket` | `go.mod` 已有，支持代理与自定义 TLS |
| 升级保护 | `upgrader` 替换前自检 + 备份 `.previous` + 慢推 | 避免改造 `daemon` 引入三端文件锁/服务管理复杂度与风险 |

---

## 3. 协议设计

### 3.1 传输

| 层次 | 选型 | 说明 |
| :--- | :--- | :--- |
| 传输 | 主：WSS；备：HTTPS 长轮询（§3.6） | 都走现有域名 `/agent-v2/` 路径；复用 `config` 中的 `.cert`、`HTTP(S)_PROXY`、`NO_PROXY` |
| 分帧 | 每条 WS Binary Message 一个 `Envelope` | 单条上限 1MB，超过走流式分片 |
| 编码 | Protobuf `Envelope`，`payload` 允许 JSON | 可直接复用 `ThirdPartyBuildInfo` 等现有 DTO |
| 保活 | 服务端每 30s Ping，客户端 90s 无数据判断连 | 10 万连接约 3.3k Ping/s，分摊到各副本可忽略 |
| 优先级 | 单写协程 + 双优先级队列 | 控制与派发消息优先，流数据其次 |
| 网关内存 | `WriteBufferPool` + 1~2KB 读写缓冲 | M0 压测确定最终值 |

### 3.2 鉴权

```mermaid
sequenceDiagram
    participant A as V2 Agent
    participant GW as agent-gateway
    participant ENV as environment

    A->>GW: 首次握手（现有 X-DEVOPS-PROJECT-ID / AGENT-ID / AGENT-SECRET-KEY 头）
    GW->>ENV: POST /internal/agent/verify（singleflight + 限速）
    ENV-->>GW: ok + agent 元信息
    GW->>GW: 缓存 hash(salt + secretKey) 与元信息（Redis，7 天）
    GW-->>A: 连接建立 + Session Token（Ed25519 签名，72h）
    Note over A,GW: 断线重连
    A->>GW: Authorization: Bearer <token>
    GW->>GW: 本地验签 + 查吊销表（不回源）
    Note over A,ENV: Agent 进程重启时 environment 不可用
    A->>GW: 首次握手（secret 头）
    GW-xENV: verify 超时 / 5xx
    GW->>GW: 比对缓存的 hash(salt + secretKey)，命中即放行
```

- **Token**：内容为 `agentId`、`projectId`、`iat`、`exp`、`kid`，有效期 72h，剩余不足 1/3 时网关主动续签。签名密钥是普通服务配置（K8s Secret），所有网关副本共用；轮换时新旧 `kid` 并存超过 72h。
- **verify 降级**：只在超时或 5xx 时用缓存哈希放行；environment 明确返回「不存在 / 已删除 / 密钥不匹配」时不降级。
- **Token 只存内存**：属于纵深防御。构建脚本与 Agent 同用户运行，本来就能读到 `.agent.properties` 中的 `secretKey`，冒充本机 Agent 的风险与 V1 相同，不在本设计防护范围。
- **吊销与限速**：Agent 删除或重装时，environment 发 MQ 事件，网关写吊销表（72h）并踢掉连接。每个网关副本对新建连限速（建议 500/s），超限返回 503 + `Retry-After`。

### 3.3 Agent ↔ 网关协议（`agent_tunnel.proto`）

```protobuf
syntax = "proto3";
package bkci.agent.tunnel.v1;
option go_package = "github.com/TencentBlueKing/bk-ci/agent/src/pkg/protocol/tunnelv1;tunnelv1";

enum FrameType {
  FRAME_TYPE_UNSPECIFIED = 0;
  REQ         = 1;  // 请求，双向都可发起
  RESP        = 2;  // 响应，按 request_id 对应
  EVENT       = 3;  // 单向事件
  STREAM_DATA = 4;  // 流式分片
  STREAM_END  = 5;
  CANCEL      = 6;  // 取消请求
  GOAWAY      = 7;  // 网关摘流，带错峰重连窗口
}

message Envelope {
  string request_id        = 1;
  string trace_id          = 2;
  FrameType type           = 3;
  // sys.*  : register / register_ack / token_refresh / state_report / metrics_report / config_update / uninstall / describe
  // ci.*   : build.start / upgrade.start / docker_debug.start / pipeline.exec
  // diag.* : agent_logs / build_logs / running_builds / host_health / docker_env / snapshots
  // 预留   : file.* / tunnel.* / plugin.*
  string method            = 4;
  bool   payload_is_json   = 5;
  bytes  payload           = 6;
  int32  code              = 7;   // 错误码见 §3.5
  string error_msg         = 8;
  int64  deadline_unix_ms  = 9;   // 绝对截止时间
  map<string,string> meta  = 10;  // caller、operator、timeoutMs（剩余毫秒数，端侧按本地时钟计时并受能力超时上限约束）
  uint32 seq               = 11;  // 流分片序号
}

// 建连后第一帧（REQ, sys.register）
message RegisterRequest {
  string agent_version         = 1;
  string worker_version        = 2;
  string os                    = 3;
  string arch                  = 4;
  string hostname              = 5;
  string agent_ip              = 6;
  string install_path          = 7;
  string started_user          = 8;
  bytes  props_json            = 9;   // 复用 AgentPropsInfo JSON
  bytes  running_builds_json   = 10;  // 本机实际在跑的构建，用于重连对账
  repeated CapabilityRef capabilities = 11;
  string registry_hash         = 12;  // 能力集合哈希，调用方按哈希缓存 Schema
  string host_fingerprint      = 13;  // 机器指纹，用于重复安装检测
  string transport             = 14;  // ws / longpoll 及降级原因
}

message CapabilityRef {
  string name        = 1;
  string version     = 2;
  string schema_hash = 3;
}

message RegisterAck {
  string session_id            = 1;
  string session_token         = 2;
  int64  token_expire_unix_ms  = 3;
  int32  metrics_interval_sec  = 4;  // 默认 60s
  bytes  initial_config_json   = 5;  // 全量配置；为空表示 environment 暂不可用，继续用本地配置（§4.3）
}

// 端侧对 ci.build.start 的响应
message BuildStartAck {
  enum Decision {
    ACCEPTED    = 0; // 已接收（含幂等命中）。永久性错误也返回 ACCEPTED，随后走 workerBuildFinish 上报失败
    BUSY        = 1; // 真实槽位已满，后台回退 QUEUE 等槽位释放
    RETRY_LATER = 2; // 临时不可用（升级中、进程退出中），后台回退 QUEUE 稍后重试
  }
  Decision decision       = 1;
  string   reason         = 2;
  int32    running_normal = 3;
  int32    running_docker = 4;
}

message GoAway {
  string reason = 1;
  int32 reconnect_min_delay_ms = 2;
  int32 reconnect_max_delay_ms = 3;
}
```

### 3.4 网关对内接口（`/internal/v1`）

调用方经 Consul 访问任意网关副本；连接不在本副本时，网关查路由后**内部一跳转发**。网关凭独立的服务令牌识别调用方，`caller` 必须与令牌匹配。跨副本转发保留原身份。

所有副本从密钥管理服务注入一致的配置。请先下发凭据并验证代理，再开启 V2 灰度。缺少必填项或重复使用服务令牌时网关会拒绝启动。

| 配置项 | 用途 |
| --- | --- |
| `AGW_TOKEN_ACTIVE_PRIVKEY_B64` | 所有副本共用的 Base64 编码 Ed25519 种子（32 字节）或私钥（64 字节）。轮换时配套设置 `AGW_TOKEN_ACTIVE_KID`、`AGW_TOKEN_PREV_KID` 和 `AGW_TOKEN_PREV_PUBKEY_B64` |
| `AGW_SECRET_HASH_SALT` | 所有副本共用的随机盐。回源明确拒绝或管理员吊销时，清理相应的降级凭据缓存 |
| `AGW_SERVICE_TOKEN` | 网关回源 Environment 使用的系统令牌 |
| `AGW_DISPATCH_TOKEN`、`AGW_ENVIRONMENT_TOKEN` | 分别配置到 Dispatch、Environment 各自的 `agent.v2.gateway.service-token`。Environment 还可吊销已删除的 Agent |
| `AGW_ADMIN_TOKEN`、`AGW_PEER_TOKEN` | 管理端可执行 drain、kick 和 revoke。副本间的运维凭据仅可执行 kick |
| `AGW_DIAG_TOKEN`、`AGW_AI_BRIDGE_TOKEN` | 可选，未配置时对应诊断调用方无权访问 |

直连时 `agent.v2.gateway.url` 指向网关根地址，`X-DEVOPS-TOKEN` 携带调用方令牌。通过 OpenResty 访问时 URL 以 `/agent-gateway` 结尾。客户端保留系统令牌头，另用 `X-BKCI-AGW-TOKEN` 携带调用方令牌。
`/auth/service` 依据服务 IP 白名单放行，白名单为空时拒绝。代理把调用方令牌转为上游的 `X-DEVOPS-TOKEN`，清空原扩展头。网关再校验调用方身份和方法权限。
`backend.conf` 由多个虚拟主机共用。部署时应限定控制面来源，核对代理还原的客户端 IP，并阻止外网绕过代理直连网关端口。

| 接口 | 用途 |
| :--- | :--- |
| `POST /agents/{projectId}/{agentId}/invoke` | 同步调用：`ci.build.start`、`ci.docker_debug.start`、`ci.pipeline.exec`、`diag.*`（`timeoutMs ≤ 30000`） |
| `POST /agents/{projectId}/{agentId}/invoke:stream` | 流式调用（SSE），调用方断开时网关向端侧发 `CANCEL` |
| `POST /agents/push:batch` | 异步下发：`sys.config_update`、`ci.upgrade.start`、`sys.uninstall`，返回逐项投递结果 |
| `GET /agents/{projectId}/{agentId}/capabilities` | 获取能力 Schema（按 `registry_hash` 缓存） |
| `POST /agents/online:batch` | 批量查在线态，返回三态：`online` / `offline` / `unknown`（依赖异常） |
| `POST /admin/drain` | 运维摘流 |

### 3.5 错误码
`0` 成功 · `1001` 不在线 · `1002` 方法不存在或版本不兼容 · `1004` 调用方无权限 · `1005` 并发 / 频率超限 · `1006` 超时 · `1007` 已取消 · `1008` 结果被截断 · `1009` 平台不支持 · `1010` 槽位已满 · `1011` 幂等重复 · `1012` 指纹冲突（疑似重复安装） · `1503` 依赖异常（Redis 等不可用，结果未知） · `1500` 端侧内部错误。

### 3.6 HTTP 长轮询（同一协议的备用传输）

参照 Engine.IO / SignalR：消息协议不变，只换承载方式，用于代理拦截 WebSocket 的机器。

| 接口 | 语义 |
| :--- | :--- |
| `POST /agent-v2/session` | 建立会话（首次握手走 secret 头，重连走 Bearer Token），鉴权通过后直接返回 `{sid, sessionToken, expireAt}`；之后首帧仍是 `sys.register` |
| `GET /agent-v2/poll?sid=&ack=<seq>` | 下行，最多挂起 25s，批量返回 `[{seq, Envelope}]`；`ack` 确认已收到的最大序号 |
| `POST /agent-v2/send?sid=` | 上行，批量发送，返回已确认的最大序号 |

- **可靠性**：上下行各自维护单调 `seq`，未确认重发、按 `seq` 去重；每会话下行缓冲上限 1MB。
- 同一会话的 `send` 串行处理，序号确认与帧处理保持一致。网关先标记会话就绪，再将 `RegisterAck` 放入下行队列。入队失败时撤销就绪状态，保留旧会话。
- `POST /agent-v2/session` 签发 `sessionToken`。后续 `poll` 和 `send` 均携带 `Authorization: Bearer <token>`。网关在转发前验签并查吊销表，归属副本还要核对会话的 `agentId` 和 `projectId`。挂起的 `poll` 唤醒后再次校验。只缓存已吊销的结果 10 秒，避免其他副本刚写入的吊销记录被旧缓存遮蔽。Redis 查询失败时沿用握手的降级策略。
- **多副本**：`sid` 编码 `podInstanceId`，请求落到其他副本时内部一跳转发；目标副本已重启则返回 `410 Gone`，Agent 重建会话。
- **切换**：WS 握手被拒、Upgrade 超时或连续 3 次建连后 10s 内被断开 → 切到长轮询；每 30 分钟试探一次 WS。
- **OpenResty 配置**：长轮询路径 `proxy_read_timeout` ≥ 60s，关闭 `proxy_buffering`。

---

## 4. 双轨隔离与核心链路

### 4.1 `transport_mode` 与切换规则
- `T_ENVIRONMENT_THIRDPARTY_AGENT` 新增字段 `transport_mode`：`HTTP_V1`（默认）/ `WS_V2`。**不靠「网关当前能否查到连接」猜测模式**，否则闪断就会误判。

| 方向 | 触发 | 服务端动作 |
| :--- | :--- | :--- |
| `HTTP_V1 → WS_V2` | 新装 V2，或老机器升级到 V2 后首次 `sys.register` 成功 | environment 原子切为 `WS_V2` |
| `WS_V2 → HTTP_V1` | 极端情况下用户手动 `rollback` 或重装老版本（不做自动回退） | 老 Agent 启动调用 `agentStartup` 时自动切回 `HTTP_V1` |

- **防抢单**：不在老 `ask` 里拒绝 V2 节点，两条链路共用 `claimQueueBuild`，按记录 ID、Agent ID 和 QUEUE 状态原子认领（§4.2）。
- **不变量：QUEUE 记录与模式无关**。排队中的构建不绑定模式，哪条链路在线就由哪条领取（老 `fetchOneQueueBuild` 本身不按模式过滤）。模式切换或关闭 V2 派发都不会让构建滞留。

### 4.2 构建直接派发

参考源码：[TPASingleQueueService.kt](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/tpaqueue/TPASingleQueueService.kt)、[ThirdPartyAgentService.kt](../../../../backend/ci/core/dispatch/biz-dispatch/src/main/kotlin/com/tencent/devops/dispatch/service/ThirdPartyAgentService.kt)。

- 单机调度与环境池调度在选机、升级检查、复用锁校验后，**全部汇流到 `TPASingleQueueService.inQueue()`**，任务已落库为 `QUEUE`。
- **注意（已核实）**：显式指定 agent 的调度**不做容量校验**（`doAgentInQueue` 注释写明），一台机器可能排上远超槽位数的构建。V2 下 `BUSY` 是常态，「完工补推」是主派发路径。
- **分流点**：`afterAgentInQueue()`（在 agent 锁外执行）。`WS_V2` 投递给 `V2BuildDispatcher`（专用线程池 + 熔断，异常只记日志，不影响原有收尾）。

```mermaid
sequenceDiagram
    participant Q as TPASingleQueueService
    participant D as V2BuildDispatcher
    participant GW as agent-gateway
    participant A as V2 Agent
    participant P as environment / process

    Q->>Q: 落库 QUEUE + 写 Redis
    Q->>D: WS_V2 -> 投递 agentId（单 agent 串行）
    D->>D: 按创建时间取最早一条 QUEUE（普通 / Docker 分开）<br/>CAS: QUEUE -> RUNNING
    D->>D: claimBuild()：组装 BuildInfo + 解密镜像凭据（与老 startBuild 共用）
    D->>GW: invoke ci.build.start（8s）
    GW->>A: REQ
    A->>A: 锁内检查并占用槽位 + 幂等去重
    alt ACCEPTED
        A->>A: 异步 job.DoBuild（执行中出错照常走 workerBuildFinish 上报）
        A-->>D: ACCEPTED
        D->>P: agentTaskStarted + BUILD_AGENT_START 广播（共用函数）
        D->>D: 继续派发该 agent 下一条
    else BUSY / RETRY_LATER / 1001 离线
        A-->>D: BUSY / RETRY_LATER
        D->>D: 条件回退：UPDATE … SET status=QUEUE WHERE id=? AND status=RUNNING<br/>写 busy_hint(agentId, 构建类型, 30s)，停止派发
    else 1006 超时（结果不明）
        D->>D: 保持 RUNNING，交给现有 tryRollBackQueue + 端侧幂等
    end
```

- **先认领再推送**：四个来源（入队、上线补推、完工补推、兜底扫描）可能并发派发同一条记录。按记录 ID、Agent ID 和 QUEUE 状态执行条件更新，只有更新成功的来源能领走任务，改派后旧 Agent 无法认领。回退时 SQL 也校验原 Agent ID 和 `status = RUNNING`，避免覆盖已改派或已取消的构建。
- **`busy_hint`**：收到 `BUSY` / `RETRY_LATER` 后写 30s 标记，期间新入队和兜底扫描都跳过该 agent；收到完工、运行数减少或上线事件时立即清除并补推。
- **永久性错误不拒绝**：参数非法、环境不满足等情况与 V1 一致——先 `ACCEPTED`，再由现有 `workerBuildFinish` 上报失败，引擎、日志、监控全部走老路径。
- **认领副作用不复制**：老 `startBuild` 中的 `agentTaskStarted`、广播事件、`ThirdPartyAgentUtils.getTicket` 解密抽成共享的 `claimBuild()`，纯重构、行为不变。
- **凭据安全**：BuildInfo 含解密后的镜像凭据，网关不记录 payload，审计只记元数据。

**补推（替代轮询的隐形重试）**：
1. **上线补推**消费 `AgentOnline` 事件，对该 Agent 启动一次串行派发。Dispatch 和 Environment 消费者抛出异常时最多尝试 4 次，耗尽后将消息转发到各自的 `.dlq` 队列。每个死信队列最多保留 1 万条，消息保留 7 天。
2. **完工补推**由完工释放槽位或端侧上报运行数减少触发。`finishBuild()` 和 `workerBuildFinish()` 复用已查询的 Agent 判断传输模式和归属项目。V1 直接跳过补推，V2 由派发线程清除对应队列的 `busy_hint` 并补推。
3. **兜底扫描**：
   - 复用 `ThirdPartyAgentMonitorService.tryRollBackQueue`（引擎 `DispatchVMStartupTaskAtom` 在作业启动阶段每 3.5 分钟调用一次，普通构建 3 分钟、Docker 10 分钟未启动即回退 QUEUE），回退后对 V2 立即补推；
   - 每 20 秒扫描在 QUEUE 停留超过 10 秒的记录，每页最多 200 条。先推进游标，再按项目、Agent 和构建类型去重。每个目标独立检查繁忙标记、查询归属项目和传输模式并提交补推。某个目标失败时继续处理本页其他目标，失败任务留在 QUEUE，待游标回绕后重试。
4. **端侧幂等**按 `(buildId, vmSeqId, executeCount)` 判断。预占时记录本次 Agent 实例 ID，普通 Worker 启动后补记 PID 和创建时间，容器启动前记录完整 ID。
   - 启动时核验上个实例的任务，存活的 Worker 由新实例接管槽位和完工上报。重推时也会核验尚未接管的记录。确认仍在执行的任务返回 `ACCEPTED`，查询出错时返回 `RETRY_LATER`。只有预占或 Worker 已消失的任务允许重新派发。
   - 已完工任务跨重启去重 15 分钟。90 天只用于回收未完结记录。旧版 90 天预占没有 Worker 身份，切换版本前应先排空旧任务。
5. **待退出时**仍确认已受理任务的重推。新任务返回 `RETRY_LATER`，由 Dispatch 回队并标忙 30 秒。Agent 等在途构建完成上报或写入本地补报队列后退出。

### 4.3 心跳、在线态、配置、删除（environment）

参考源码：[ThirdPartyAgentMgrService.kt](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/service/thirdpartyagent/ThirdPartyAgentMgrService.kt)、[ThirdPartyAgentHeartBeatJob.kt](../../../../backend/ci/core/environment/biz-environment/src/main/kotlin/com/tencent/devops/environment/cron/ThirdPartyAgentHeartBeatJob.kt)。

| 职责 | `HTTP_V1`（不变） | `WS_V2` |
| :--- | :--- | :--- |
| 在线 / 离线 | `HeartBeatJob` 每 10s 扫表，50s 无心跳判离线 | `HeartBeatJob` 跳过 V2；网关的上下线事件更新状态 + 定期对账（见下） |
| 元数据同步 | 每次心跳全量比对 | `sys.register` 全量同步；运行中仅变化时发 `sys.state_report` |
| 任务快照与监控 | 每次心跳写 Redis 心跳 key 与指标 | 构建启停即时上报 + 每 60s `sys.metrics_report`，**按老 `NewHeartbeatInfo` 格式写同一个 Redis key**，页面无需区分新老 |
| 配置下发 | 下次心跳响应带回 | `RegisterAck` 下发全量；修改后立即推 `sys.config_update` |
| 删除卸载 | 心跳返回 DELETE | 立即推 `sys.uninstall` + 写吊销表 + 踢连接 |
| 新装导入 | `agentStartup` 置 `UN_IMPORT_OK`，用户点导入 | verify 允许 UN_IMPORT 状态建连；`sys.register` 复用 `agentStartup` 的状态流转（抽成共享函数） |
| 重复安装 | `startRemoteIp` 比对 + 告警 | `host_fingerprint` 不同的两台机器 10 分钟内互踢超过 3 次 → 拒绝后来者（`1012`）+ 告警，被拒方长退避 |

- 重连时网关将 `running_builds_json` 作为 `runningBuildsJson` 传给 environment。普通任务与 Docker 任务分别按完整列表计数，各保留前 10 条明细。两类字段都存在时，`null` 和空数组均表示该类任务为空。快照缺失或无法解析时，只在心跳不存在时初始化，保留已有繁忙数。
- 同步注册成功后，网关仍发布 `AGENT_ONLINE` 供 Dispatch 补推，并在事件载荷中标记 `registrationApplied=true`。Environment 跳过该事件的 `onlineBatch` 回查与重复写库。对旧版网关或降级注册产生的上线事件，Environment 仍会核对当前会话后再补偿。
- **environment 不可用时注册降级**：网关返回 `initial_config_json` 为空的 `RegisterAck`（Agent 继续用本地配置），上线事件与注册元数据进入网关本地有界队列，environment 恢复后补同步。若是机器首次以 V2 注册，`transport_mode` 暂未切换，构建停在 QUEUE 不丢，切换后由兜底扫描派发。
- **跨副本重连防假离线**：断连后有 60s 宽限期，到期发 `AgentOffline` 前重新读 Redis 路由，只有路由不存在或 `sessionId` 仍是本副本的旧会话才发离线事件。上下线事件按 5s 批量投递。
- **在线态定期对账**（`V2OnlineReconcileJob`，每 5 分钟）：覆盖网关副本被强杀、MQ 丢消息导致的状态漂移。
  - `online:batch` 返回 `unknown`（依赖异常）的条目本轮跳过；
  - DB 在线但网关明确离线、且连续 2 个周期 → 标离线；DB 离线但网关在线 → 立即标在线；
  - **熔断**：单轮拟标离线数超过在线 V2 总数的 20% 时，暂停写库并告警，防止 Redis 或网关故障时误把全网标离线。

### 4.4 升级、Docker 调试、Pipeline

| 模块 | `HTTP_V1`（不变） | `WS_V2` |
| :--- | :--- | :--- |
| 升级（`AgentUpgradeJob`） | 每 30s 算出一批（≤500）写 Redis，等 Agent 空闲时 ask 领取 | 按控速节奏 `push:batch` 下发 `ci.upgrade.start` 并设升级中标记；Agent 有构建在跑时返回「正在构建」，稍后重发 |
| Docker 调试（`ThirdPartyAgentDockerService`） | 写库后 `loopWait` 等 Agent 轮询领取 | 写库后直接 `invoke ci.docker_debug.start`，秒级返回 `debugUrl` |
| Pipeline（`ThirdPartyAgentPipelineService`） | `addPipeline` 写库 PENDING，等 ask 领取 | 写库后直接 `invoke ci.pipeline.exec` |

**升级失败防循环**（仅改服务端）：
- 按优先项目、普通项目分页选取。暂停、已下发且仍在等待版本确认的 Agent 不占本轮名额。`FinishUpgrade(success=true)` 不能代替真实版本确认。
- 若某台机器因 `self-check` 失败放弃替换或升级异常未生效，服务端需防止每 30s 无限重复下发。
- **计时起点**：以指令**实际下发**时刻为准——V1 是 dispatch 的 `checkIfCanUpgradeByVersionNew`（只在 Agent 空闲询问时发生），V2 是 `ci.upgrade.start` 被端侧接受。
- **计数规则**：下发 15 分钟后版本仍未变化 → 失败 +1；累计 2 次 → 暂停该机器升级到此版本并告警。Agent 回报 `FinishUpgrade(success=false)`（因领到构建或拿不到锁跳过）或 V2 返回「正在构建」时**不计失败**。

**约束（已核实）**：服务端升级文件全局只有一份（`DownloadAgentInstallService.downloadUpgradeFile` 按文件名读同一份文件）。V2 放上去后，新装机器自然拿到 V2；老机器只有被 `AgentUpgradeJob` 选中才会升级，节奏由负责人控制。

### 4.5 老链路改动点与一键关闭

V2 逻辑放在独立包（`dispatch/.../v2/`、`environment/.../v2/`），通过 `AgentV2Hooks` 和 `AgentV2DispatchHooks` 接入。全局开关 `agent.v2.enabled=false` 时注入空实现，恢复原链路行为。此时 V1 升级也会停止记录和检查重复升级次数。

| 服务 | 改动点 | 性质 |
| :--- | :--- | :--- |
| dispatch | `afterAgentInQueue`：V2 投递派发器 | 一行钩子 |
| dispatch | `startBuild`：认领副作用抽为 `claimBuild()` | 纯重构 |
| dispatch | `finishBuild` / `tryRollBackQueue`：触发补推 | 一行钩子 |
| dispatch | `checkIfCanUpgradeByVersionNew`：记录升级下发时刻 | 一行钩子 |
| dispatch | Docker 调试：V2 直推替代 `loopWait` | 分支 |
| environment | `HeartBeatJob`：跳过 V2 | 查询条件 |
| environment | `agentStartup`：状态流转抽为共享函数；老 Agent 启动时切回 `HTTP_V1` | 纯重构 + 一行 |
| environment | `AgentUpgradeJob`：V2 直推 + 升级失败计数 | 分支 |
| environment | `addPipeline`、删除节点、修改配置：V2 推送 | 一行钩子 |
| environment | 新增：verify 接口、在线态事件消费、`V2OnlineReconcileJob` | 纯新增 |

关闭 V2 派发后，V2 机器的构建停在 QUEUE 不丢，连接不受影响，重新打开后由兜底扫描恢复。

---

## 5. agent-gateway

### 5.1 模块

```text
agent-gateway/
├── cmd/server/main.go
├── internal/
│   ├── auth/      # 首次握手回源 + verify 降级缓存、Ed25519 签发 / 验签、吊销表
│   ├── conn/      # WS 升级、单写协程、双优先级队列、Ping、背压
│   ├── longpoll/  # 长轮询会话（seq/ack、25s 挂起），与 WS 共用 session 抽象
│   ├── session/   # agentId → 连接；同一 agent 只保留一个连接
│   ├── route/     # Redis 路由 + podInstanceId 存活；跨副本一跳转发
│   ├── rpc/       # request_id 关联、deadline、CANCEL、SSE 桥接
│   ├── api/       # /internal/v1 + 服务间鉴权；caller → 允许的方法前缀
│   ├── events/    # 上下线事件：宽限期、二次校验、批量投递、本地积压
│   ├── audit/     # 调用审计（只记元数据）
│   └── drain/     # SIGTERM：Consul 反注册 → 分批 GOAWAY → 等待连接清空
└── pkg/protocol/  # 与 Agent 共享的协议包
```

### 5.2 路由与依赖降级
- **`podInstanceId`**：网关进程每次启动生成 UUID，不用 Pod 名，防止同名重建后旧路由被误判存活。
- **路由**：`bkci:agw:route:{agentId}` = `{podInstanceId, sessionId, connectedAt}`，建连时写、续签 Token 时顺手刷新，7 天兜底 TTL；断连时 Lua CAS 删除（`sessionId` 匹配才删）。
- **副本存活**：`bkci:agw:pod:{podInstanceId}`，TTL 15s，每 5s 续期——全集群唯一的周期写入。读路由时同时校验存活（本地缓存 2s）。
- **Redis 不可用**：已有连接保持；吊销表用本地缓存；路由写入暂存内存，恢复后补写；`online:batch` 返回 `unknown`；转发查不到路由返回 `1503`，调用方按「结果未知」处理（构建保持 QUEUE）。
- **MQ 不可用**：上下线事件写本地有界队列（10 万条），恢复后补发，遗漏由对账兜底。

### 5.3 容量

| 项 | 规划 |
| :--- | :--- |
| 单副本连接数 | 目标 1.5 万，告警 2 万（M0 压测定稿） |
| 单副本资源 | 2C / 2GB 起步 |
| 5 万台 | 4 + 1 副本 |
| 10 万台 | 8 + 2 副本 |
| 系统参数 | `ulimit -n ≥ 100k`，核对 conntrack |

### 5.4 接入与摘流
- **复用现有域名**：各 zone 的 OpenResty 新增 `/agent-v2/` location，开启 WebSocket Upgrade，转发到 agent-gateway；`proxy_read_timeout` ≥ 120s（WS）/ 60s（长轮询），长轮询关闭 `proxy_buffering`；WS 走独立 upstream，避免与普通 HTTP 争用连接池。
- **OpenResty reload**：设置 `worker_shutdown_timeout`（建议 5~10 分钟），旧 worker 超时后断开的连接由 Agent 错峰重连（首次随机抖动 `1s~10s` + Token 本地验签 + 网关限速 500/s），尖峰可控。
- **网关发版**：SIGTERM → Consul 反注册 → 60s 内分批 `GOAWAY` → Agent 错峰重连到其他副本 → 超时关闭剩余连接。

---

## 6. V2 Agent

### 6.1 目录

```text
pkg/
├── kernel/      # 新增：能力注册表（Schema / 并发 / 预算）、调度（deadline / cancel / 审计）
├── transport/   # 新增：WSS + 长轮询、内存 Token、退避重连、GOAWAY、双优先级队列
├── localstate/  # 新增：本地配置（LKG）+ 发件箱（bbolt）
├── ci/          # 新增：薄适配层，注册 ci.build.start（槽位 + 幂等）/ upgrade / docker_debug / pipeline
├── diag/        # 新增：诊断工具 + 脱敏 + FlightRecorder + 输出预算
├── protocol/    # 新增：共享协议代码
├── agent/       # 重构：入口拉起 Kernel + Transport + Supervisor，不含 V1 主循环
├── upgrader/    # 小改：替换前跑 self-check + 顺手备份 .previous（§7.3）
├── component/   # 后续泛化为插件宿主（§6.5）
├── agentcli/    # 抽取：diagnose.go 检查函数改为返回结构体；新增 self-check 与手动 rollback 子命令
└── mcp/         # 改造：变为能力注册表的本地只读前端（§6.6）
```

- **`cmd/daemon/` 保持原样，不做改动**。
- 复用已有的 `suture/v4` 监管 transport、FlightRecorder 等后台服务；业务执行包内部不重写。
- 在 `exiterror`、Docker 启动失败、worker 拉起失败、构建启停处发事件，驱动 FlightRecorder 与状态上报。

### 6.2 连接状态机

```text
BOOT（读本地配置，立即拉起内核，不等待后台）
  ▼
CONNECTING（WSS → 长轮询）──成功 + sys.register──► ACTIVE
   ▲                                                  │ 断开 / 90s 无数据 / GOAWAY
   └──── BACKOFF（首次 1s~10s 随机抖动，指数退避至 30s，遵守 Retry-After）◄┘
```

- 收到 `GOAWAY` 时在 `[min, max]` 随机窗口内主动断开并用内存 Token 重连到新副本；非 `GOAWAY` 意外断连（如 OpenResty reload）首次退避在 `1s~10s` 内全随机抖动，削平握手尖峰。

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
	// Handle 必须遵守 ctx 的截止时间和取消；stream 不为 nil 时可分片输出
	Handle(ctx context.Context, req Request, stream StreamWriter) (Result, error)
}
```

### 6.4 诊断工具（本期交付）

全部只读、端侧脱敏；默认输出 32KB（可游标续读），硬上限 256KB；单机诊断并发 ≤ 2。

| 能力 | 输入 | 输出 | 平台差异 |
| :--- | :--- | :--- | :--- |
| `diag.agent_logs` | `level`, `keyword`, `since_minutes`, `cursor` | 匹配日志行 + 最近连接 / 错误摘要 | 全平台 |
| `diag.build_logs` | `build_id`, `vm_seq_id`, `cursor` | worker 退出码、`exiterror`、日志尾部、工作目录状态 | 全平台 |
| `diag.running_builds` | — | 在跑构建、PID、时长、进程树资源（迁移自 `mcp/tools.go`） | 全平台 |
| `diag.host_health` | `check_gateway` | 磁盘 / inode、可写性、DNS/TCP/TLS/代理、证书、时钟偏移（复用 `agentcli/diagnose.go`） | OOM 记录仅 Linux |
| `diag.docker_env` | `container_id?`, `check_network` | daemon 状态、`daemon.json`（脱敏）、网络 / bridge、路由表、`ip_forward`、overlay2 占用、最近退出事件 | macOS / Windows 返回可获取部分 |
| `diag.snapshots` | `build_id?`, `limit` | FlightRecorder 失败快照 | 全平台 |

**FlightRecorder**：只在基础设施类失败时触发（`exiterror` 枚举、Docker 启动失败、worker 拉起失败），用户脚本 `exit != 0` 不触发；每分钟最多 3 次，单次采集 < 1s，单份 ≤ 100KB，保留 20 份或 24h，目录权限 0600。

### 6.5 插件宿主（M3）
泛化现有 `pkg/component`（已具备 manifest 下载、sha256 校验、原子替换、`.previous` 回滚、suture 监管）：
- **常驻型组件**（如 collector）：只用宿主的下载、校验、升级回滚、监管能力。
- **工具型插件**：用 MCP stdio 最小子集（`initialize` / `tools/list` / `tools/call`，固定版本），由宿主注册为 Kernel 的 Handler；宿主容忍插件 stdout 的非 JSON-RPC 行并接管 stderr；长流式输出仍在 Agent 进程内实现。

### 6.6 本地 MCP
`pkg/mcp` 不再单独维护工具，改为能力注册表的本地前端：只暴露只读能力，监听 127.0.0.1，默认关闭。

---

## 7. 韧性与升级保护

### 7.1 静态稳定性（后台挂了 Agent 不挂）
- **启动不依赖后台**：先用本地配置（LKG）拉起内核再建连，不再像现在这样在 `AgentStartup` 失败时循环阻塞。
- **断连不影响构建**：不退出、不杀 Worker、不清理工作空间。
- **本地发件箱**（bbolt）：只存 Agent 自身产生的离散事件——`build_start_failed`、`exit_error`、`upgrade_finished`、`pipeline_result`；正常构建完工与日志仍由 Worker 直连后台。连上后按幂等键补发；上限 10MB / 7 天。
- **重连对账**：`sys.register` 带本机在跑构建列表，服务端与 DB 中 RUNNING 记录核对。
- **重连节奏**：首次 `1s~10s` 随机抖动，指数退避至 30s，遵守 `Retry-After` 和 `GOAWAY` 窗口。
- **鉴权兜底**：72h Token 本地验签；进程重启后的首次握手由 verify 降级缓存兜底（§3.2）。
- **进程自身**：Handler 有 panic 恢复与 suture 监管；网络错误不得 `os.Exit`。

### 7.2 长轮询兜底
WS 被拦截自动切长轮询（§3.6），上层无感知；`RegisterRequest.transport` 上报降级原因，便于统计。

### 7.3 极简升级安全阀与发布节奏（不动 `cmd/daemon`）
由于不回退 V1 且升级采用小批次慢推，不做复杂的 daemon 自动观察期回滚与带外救援，仅保留两道极低成本的安全阀：

1. **升级前冒烟自检（`upgrader`，~20 行）**：
   - 下载完新 `devopsAgent` 并通过现有二进制签名校验后、**覆盖旧文件之前**，先以子进程执行 `./devopsAgent.new self-check`（硬超时 **12s**，Windows 加 `SysProcAttr{HideWindow: true}`）。
   - `self-check` 校验：二进制可正常启动、动态库齐全、本地 `.agent.properties` 可解析、初始化 Registry、Dispatcher、CI 和诊断能力。用安装目录中的现有凭据、代理和证书探测 `POST /agent-v2/session`，失败时尝试 WebSocket 握手。网络总预算 10 秒，任一路径通过鉴权即放行。探测不发 `sys.register`，不接管路由，不打开运行中进程的本地状态库。
   - 自检失败时记录原因并保留旧二进制。仍在运行的旧进程继续服务，已经退出的旧进程由原 daemon 重新拉起。
2. **顺手备份 `.previous` + 手动命令（~30 行）**：
   - `upgrader` 替换前将旧二进制复制备份为 `devopsAgent.previous`。
   - 极少数机器若遇极端环境问题，用户可手动执行 `./devopsAgent rollback`（换回 `.previous` 并重启）或现有 `reinstall` 自救。
3. **分批慢推 + 随时叫停**：
   - 新装机器默认 V2；存量机器由负责人按项目慢慢推。
   - V2 新版本放量：内部项目（2~3 周，覆盖全部 OS、架构、安装方式：systemd root / 用户级、直接启动、macOS launchd、Windows 服务、Windows Session）→ 1% → 5% → 20% → 50% → 100%，每批 ≥ 3 天，按 agentId 哈希分桶。
   - 批次内注册失败率 / 崩溃率超阈值，或后台健康度下降时，自动暂停后续批次。

### 7.4 故障矩阵

| 故障 | 端侧表现 | 恢复 |
| :--- | :--- | :--- |
| dispatch / environment 挂了 | 连接不断，在跑构建照常；重启过的 Agent 靠 verify 降级缓存连上 | 恢复后对账、补发，无需人工 |
| Redis 不可用 | 已有连接保持；派发返回「结果未知」，构建停在 QUEUE | 恢复后补写路由，兜底扫描继续派发；对账遇 `unknown` 跳过 |
| MQ 不可用 | 事件在网关本地积压 | 恢复后补发，对账兜底 |
| 网关副本被强杀 | 其上机器重连到其他副本 | 自动；没重连上的由对账在 ≤10 分钟内标离线 |
| OpenResty reload | 超时后部分连接断开 | `1s~10s` 错峰重连，自动恢复 |
| 代理拦截 WS | 切换长轮询 | 自动，每 30 分钟试探 WS |
| zone 未开通 `/agent-v2/`、证书或代理导致双通道都无法鉴权 | 自检拦截替换，保留旧版并记录失败 | 修复接入配置后重新自检。已升级后才发生的网络故障仍依赖恢复网络或手动回退 |
| 升级包损坏或启动配置解析异常 | `upgrader` 替换前 `self-check` 拦住，保持旧版不变 | 自动拦截；升级失败计数防反复重升 |
| 新版本能连上但行为错误 | 批次放量熔断暂停扩散 | 服务端推送修复版 V2 升级包 |
| 极个别机器遇罕见系统兼容崩溃 | 爆炸半径锁死在当前灰度小批次 | 手动 `devopsAgent rollback` 或 `reinstall` |

---

## 8. 安全
1. **本期只有只读能力**：不提供通用 shell 和任意路径读取，路径参数做白名单根目录校验并防软链接逃逸。
2. **调用方限制**：网关按服务令牌绑定的身份限制可调方法（dispatch 只能调构建和调试派发；environment 只能调配置、升级、Pipeline、卸载；诊断类调用方只能调 `diag.*`）。
3. **端侧脱敏**（`diag/redact.go`）：`secretKey`、Docker 凭证、`Authorization` / `Token` / `Password` / `Secret` 键值、URL 中的账号密码、常见云厂商 AK，配独立单测语料。
4. **审计**：网关记录调用元数据（trace_id、caller、operator、agent、method、耗时、结果大小）；端侧写 `logs/audit.log`（保留 7 天），机器主人可自行核对。
5. **资源保护**：诊断降低进程优先级、遵守 deadline、不递归扫描大目录。
6. **升级包签名**：V2 升级包需通过老 Agent 现有的 `verifyUpgradeBinaries`（Windows 证书 / macOS Team ID，Linux 当前未校验）。
7. **威胁模型边界**：构建脚本冒充本机 Agent 不在防护范围（与 V1 相同）；防护重点是网络侧窃取与跨机冒用。

---

## 9. 后续演进（本期不做，协议已预留）

| 能力 | 要点 |
| :--- | :--- |
| **AI 接入** | 新增 AI Bridge：按能力 Schema 自动生成 AI Tool；接入权限中心校验发起人对节点的权限；构建日志等内容按不可信数据处理 |
| **变更类能力与审批** | 引入能力等级（只读 / 受限操作 / 变更执行）、机器本地等级上限（云端只能调低）、一次性授权审批 |
| **文件下发** `file.*` | 控制面下发签名任务，数据面直连 fileGateway 分片下载 + 校验 + 原子落盘，本地记录 `task_id` 保证幂等 |
| **云桌面隧道** `tunnel.*` | 每个会话单独建 WS 连到独立的 tunnel-relay，不占控制面连接 |
| **User Session Agent** | 登录态轻量进程，经本地 IPC 连到 Agent，解决 Windows Session 0 与 macOS GUI 限制 |
| **端侧 AI / 热更新探针** | 基于 §6.5 的工具型插件宿主 |

---

## 10. 里程碑

| 里程碑 | 交付 | 验收 |
| :--- | :--- | :--- |
| **M0 设计冻结与压测** | 冻结 proto 与对内接口；网关骨架（缓冲池、`podInstanceId`、长轮询会话）；10 万模拟连接压测；OpenResty 测试环境配通 `/agent-v2/` | 确定单副本连接上限；5 万连接 60s 内完成 GOAWAY 迁移；模拟 OpenResty reload 后错峰重连平稳 |
| **M1a 内核 + 韧性 + 构建主链路** | 网关上线；V2 Agent 内核、双传输、本地配置与发件箱；`upgrader` 替换前 `self-check` + `.previous` 备份 + 手动 `rollback`（不动 `daemon`）；后台 `transport_mode`、构建直接派发与补推、在线态事件与对账、verify 降级、注册降级、配置下发、导入、重复安装检测、升级失败计数、一键关闭。**仅内部项目** | **韧性**：停 dispatch + environment 1 小时（期间重启部分 Agent）不崩、不丢单；拦截 WS 自动切长轮询；注入坏包验证 `self-check` 拦截不覆盖旧版；强杀网关副本 + 部分机器关机，≤10 分钟状态修正；停 Redis / MQ 各 10 分钟，已有连接不断且对账不误标<br>**派发**：断网 / 重启 / BUSY / 跨副本切连 / 四路并发派发，不丢单、不重跑、无假离线；关闭开关后老链路零回归 |
| **M1b 功能对齐 + 外部灰度** | 升级直推、Docker 调试直推、Pipeline 直推；功能对齐清单（构建 / 在线态 / 配置 / 升级 / 调试 / Pipeline / 删除 / 导入）全部通过 | 清单 100% 通过后开始外部灰度（§7.3），新装机器默认 V2 |
| **M2 诊断工具与对内接口** | 6 个 `diag.*` + FlightRecorder + 脱敏 + 审计；能力 Schema 查询与 `invoke` / `invoke:stream`；本地 MCP 改造 | 用真实故障集（Docker 网段冲突、代理 / 证书错误、磁盘满、worker 拉起失败）通过接口取到定位所需信息 |
| **M3 插件宿主** | `pkg/component` 泛化；collector 迁入；新增 1 个外置诊断插件 | 不升级主 Agent 即可发布新诊断插件 |
| **M4+** | AI 接入、文件下发、云桌面、端侧 AI（§9） | — |

重点指标：V2 重连率、长轮询占比与原因、`self-check` 拦截次数、派发成功率与 BUSY / 补推占比、跨副本离线误判（目标 0）、对账修正次数。

---

## 11. 风险

| 风险 | 缓解 |
| :--- | :--- |
| 代理拦截 WebSocket | 自动切长轮询；按原因统计后定向治理 |
| 后台故障导致 Agent 失联或崩溃 | 静态稳定性 + verify 降级 + 重连对账（§7.1） |
| 坏包或配置兼容异常导致启动崩 | 替换前 `self-check` 拦截 + 分批慢推 + 随时暂停 + 手动 `rollback`（§7.3） |
| Redis / 网关故障时对账误标全网离线 | 三态返回 + 20% 熔断（§4.3） |
| 显式指定调度下 BUSY 频繁、重复派发 | 先 CAS 再推送；单 agent 串行；`busy_hint`（§4.2） |
| 重复安装互踢 | 指纹 + 互踢计数，拒绝后来者（§4.3） |
| 跨副本切换假离线 | `podInstanceId` + 宽限期二次校验（§4.3） |
| OpenResty reload 引发重连 | `worker_shutdown_timeout` + `1s~10s` 错峰重连（§5.4） |
| 诊断影响构建 | 并发 ≤ 2、deadline、输出预算、降低进程优先级 |
| 开源私有化部署无网关 | 不部署网关时机器保持 V1，与现状一致；网关作为 Helm 可选组件 |

---

## 12. 需要确认的事项

本版按理想情况设计，以下前提需要逐项确认。确认结果不影响整体架构，只影响参数或实施细节。

**运维 / OpenResty（影响 M0、M1a）**
1. 各 zone 的 OpenResty 能否新增 `/agent-v2/` location（WebSocket Upgrade + 长轮询配置，§5.4）？
2. OpenResty 平时 reload 的频率？能否设置 `worker_shutdown_timeout`（建议 5~10 分钟）？
3. OpenResty 的文件描述符与 `worker_connections` 是否有余量承载 5 万+ 长连接（每条连接两端各占一个）？
4. agent-gateway 部署到哪个集群 / 命名空间，能否按 4 + 1 副本起步？

**后台 / 数据库（影响 M1a）**
5. `T_ENVIRONMENT_THIRDPARTY_AGENT` 新增 `transport_mode` 字段，DDL 走什么流程？
6. Redis、RabbitMQ 能否承载新增内容（5 万条路由 key、verify 缓存、上下线事件），是否需要独立实例？
7. 网关凭据的生成、分发、轮换和紧急吊销由谁负责？开源 Helm 默认如何初始化？建议由平台运维管理，`AGW_SERVICE_TOKEN` 使用 Environment 已认可的系统令牌。其余凭据建议优先引用 `existingSecret`，首次安装未指定且集群内无旧 Secret 时，生成 Base64 编码的 32 字节 Ed25519 种子、随机盐及各调用方独立随机令牌。各副本、扩容和升级复用同一组凭据，按服务最小权限挂载。离线渲染时预先提供 Secret。此方案待确认，当前需按网关配置表显式提供凭据。

**发布与范围（影响 M1b）**
8. 新装机器的安装包是否与升级文件同源（放上 V2 后新装即为 V2）？
9. 命令管道（`ThirdPartyAgentPipelineService`）目前是否还有使用？如果很少用，V2 可以延后支持。

**默认参数（可先按默认值实施，后续调整）**
10. Token 72h、对账熔断阈值 20%、内部灰度 2~3 周——是否接受这些默认值？
