# idp-host

IDP TELOS 的 Agent Hosting & Coordination：`idp-host` 一个二进制，同时是 API 与 Worker。设计决策见 [`docs/adr/ADR-0001-host-design.md`](docs/adr/ADR-0001-host-design.md)。

状态：**M1（PATH A 全链路）与 M2（可对外服务）已完成并实测**：Agent 定义与不可变发布（四眼）、Skill 注册与发布（嵌入 agent release）、Session / Thread / Run、持久化 Run 状态机与事件日志、租约 + fencing 的 Worker（可独立扩缩）、Go 自研 harness、OpenAI 兼容 / Anthropic / Gemini 三个模型适配器、经 idp-mcp 网关的工具调用（静态凭据或 RFC 8693 委派，与真实 Keycloak 联调通过）、用户确认、租户级配额与预算、AG-UI 流式接口、RLS、审计、指标、追踪、TLS、Kubernetes 清单；契约 `idp.telos.host` 1.15.0（待平台 idp-contracts 发布）。**M3、M4、M5 完成**（ADR 第 11–13 节）：子 agent（父 Run 委派出的子 Run，`AWAITING_SUBAGENT`，D22）、Skill 资源（内联与按需 `resource__read`，D23）、可配置的 Skill 合并规则（D24）、授权码 + PKCE 登录与 EER 工作负载客户端的 OIDC 端到端（D25）、评估门禁（`POST /api/v1/releases/{id}/evaluate`，`EVALUATION_REQUIRED`，D26）、输入护栏（不可信内容定界与注入检测，D27）、输出过滤（租户与发布件的禁用模式、PII 脱敏、外部分类器，`GUARD_BLOCKED`，D28）、模型路由（cost / latency / capability，D29）、A2A 服务端与客户端（`/a2a/agents/{ref}`，远端子 agent，D30）、外部 harness worker（provider 种类 `harness-worker`，`deploy/harness-worker/worker.py`，D31）。**D32 完成**（ADR 第 14 节）：发布件 `context.cmi = true` 时运行创建以调用方身份向 idp-cmi 解析 ContextPackage，条目作为 developer 上下文交给模型，`contextPackageId` 记在运行上；后续步骤复验包（`context.onStale`：continue / refresh / fail，CMI D24）。真实模型门禁在本地 Qwen（OpenAI 与 Anthropic 两种线上格式）上通过。

## 组成

```
调用方（Workspace / API）──AG-UI (SSE) / REST──▶ idp-host ──MCP (tools/list, tools/call)──▶ idp-mcp 网关 ──▶ 上游 MCP 服务器
                                                   │  模型适配器（OpenAI 兼容 / Anthropic）──▶ 模型端点
                                                   └─ PostgreSQL（FORCE RLS）：agents、releases、threads、runs、events、tool_calls、audit
```

- **AgentRelease**：Agent 的定义（指令、模型配置与回退、工具允许列表、确认策略、限制）编译成规范化 JSON + SHA-256 的不可变发布件；审批人不能是创建人；Run 记录它运行的 release 摘要。
- **Run 是状态机 + 事件日志**：`QUEUED → RUNNING → (AWAITING_INPUT ⇄ RUNNING)* → COMPLETED | FAILED | CANCELED`；每次迁移一个事务；AG-UI 事件（含流式文本增量）落库，SSE 从事件表读，`Last-Event-ID` 续传，任何副本都能服务任何 Run 的流。
- **Worker**：`SELECT … FOR UPDATE SKIP LOCKED` 认领、租约心跳、fencing epoch；旧 Worker 的写入被拒；副本任意扩缩。
- **Harness**：组装上下文 → 流式调模型 → 工具调用逐个过允许列表与确认策略 → 经网关执行 → 下一步；每步、每个调用、每次用量都是事件。前端工具（RunAgentInput.tools）由调用方执行。
- **HOST 不内建工具、不持有企业任务状态**：工具目录、授权、参数校验、审计在 idp-mcp；Goal / Task / Execution / Checkpoint 归 EER，Run 记录 EER 的 `executionRef`。
- **EER 的 Agent 回合由 HOST 提供（D19–D21）**：EER 的每个回合 = HOST 的一个 Run，用 `forwardedProps` 的 `idp.host/toolExecution: caller`（只给模型 EER 声明的能力、只调一次模型、调用提议交回 EER）、`idp.host/releaseDigest`（钉住发布件）、`idp.host/executionRef`、`idp.host/maxOutputTokens`。授权、审批、派发、补偿、验证仍在 EER。
- **确认，不是审批**：确认策略要求的工具调用让 Run 等待所有者本人确认（绑定参数摘要、有过期）；企业审批归 EER / Workspace。
- **身份**：OAuth bearer JWT（JWKS）；HOST 代用户调网关用 RFC 8693 委派令牌，Run 创建时换取、AES-256-GCM 加密保存、Worker 执行时使用；开发拓扑用静态 API Key。

## 目录

| 路径 | 内容 |
|---|---|
| `cmd/idp-host` | 可执行程序（`serve` = API + Worker 池；`worker` = 只跑 Worker 池，可独立扩缩；`migrate` / `ensure-login` / `seed-tenant` / `dev-token` / `new-key`；配置见文件头部注释） |
| `internal/agent` | AgentRelease：定义、校验、密封与打开 |
| `internal/run`、`harness`、`worker` | Run 模型；推理循环；认领与心跳 |
| `internal/agui`、`api` | AG-UI 消息、RunAgentInput 与事件；REST + AG-UI + SSE |
| `internal/model`、`adapters/providers/{openai,openairesponses,anthropic,gemini,harnessworker}` | 模型接口与各适配器 |
| `internal/mcpclient` | 对网关的 MCP 2026-07-28 客户端 |
| `internal/credential`、`adapters/identity`、`internal/authorization` | 令牌交换与加密；JWT/JWKS 与开发令牌；角色 |
| `adapters/store/postgres`、`migrations/` | 仓库、迁移、RLS、租约与 fencing |
| `internal/config`、`internal/observability`、`internal/transport` | providers/gateways 配置文件；日志、追踪（自写 OTLP/HTTP JSON 导出器）、指标；HTTP、SSE、TLS |
| `api/openapi.yaml`、`api/contracts/` | OpenAPI 3.1（测试保证与路由一致）；契约 `idp.telos.host` 1.17.0（待平台发布）的权威副本与一致性测试（`go test ./internal/run -run TestContract`） |
| `tests/integration`、`tests/e2e`、`tests/live`、`tests/deploy`、`tests/fixtures` | 真实 PostgreSQL 上的进程内全链路；compose 端到端；真实模型门禁；Kubernetes 清单一致性；模型与 MCP 的测试替身 |
| `deploy/` | 镜像（scratch）、compose 拓扑（含 idp-mcp 的发布镜像）、端到端驱动脚本、Kubernetes 清单 |

## 使用

```bash
make test               # gofmt、vet、单元测试（-race）：适配器、harness、契约、OpenAPI、清单
make test-integration   # Docker 中起临时 PostgreSQL，跑全链路集成测试（API + Worker + 假模型 + 假网关）
bash deploy/e2e.sh      # 构建镜像，起 compose 拓扑（真实 idp-mcp 网关与 MCP SDK 上游、模型替身容器），跑端到端；KEEP=1 保留
MODE=oidc bash deploy/e2e.sh  # 同上，身份来自 Keycloak：用户令牌经 JWKS 校验，HOST 以 RFC 8693 委派令牌调网关（审计主体 = 用户，actor = idp-host）
IDP_LIVE_OPENAI_URL=http://127.0.0.1:8080/v1 IDP_LIVE_ANTHROPIC_URL=http://127.0.0.1:8080 IDP_LIVE_MODEL=<model> make test-live
IDP_LIVE_RESPONSES_URL=https://api.openai.com/v1 IDP_LIVE_RESPONSES_MODEL=gpt-5.5 IDP_LIVE_RESPONSES_KEY=<key> make test-live   # openai-responses 种类：三个很小的真实请求
IDP_LIVE_IMAGE_KIND=openai IDP_LIVE_IMAGE_URL=http://127.0.0.1:8080/v1 IDP_LIVE_IMAGE_MODEL=<能看图的模型> go test -count=1 -v -run TestLiveImageTokens ./tests/live/   # 一张图真实占多少 token，与估计并排（D338）；KIND 也可以是 openai-responses，IDP_LIVE_IMAGE_KEY 可选；六个尺寸各两个很小的请求
go test ./internal/run -run TestContract -update   # 改了 AgentRelease / Run 后重新生成契约示例
```

CI 与 `deploy/e2e.sh` 里的第三方镜像（PostgreSQL、Keycloak、trivy）先由 `deploy/pull-image.sh` 显式拉取并重试（最多 5 次，间隔 15、30、60、120 秒；本机已有则跳过），因为公共 registry 对匿名拉取按来源地址限流，而 CI 的 runner 与许多项目共用地址。

`deploy/e2e.sh` 需要 idp-mcp 仓库构建的 `idp-mcp:dev` 与 `idp-fixture-upstream:local` 镜像（它们是 MCP 基础设施的发布件，HOST 只消费）。

配置文件（`IDP_HOST_CONFIG`）登记模型端点与网关：

```yaml
providers:
  - name: local
    kind: openai
    baseUrl: http://127.0.0.1:8080/v1
    models:                          # D52: what the host knows about the models this provider serves (key: the release's model name)
      - name: qwen3.8-flash-next-iq3_xxs
        contextWindow: 131072        # tokens. REQUIRED for D52 to apply to this model (see below); without it nothing changes
        maxOutputTokens: 32768       # D60: the most one answer may write, sent with every request (default 32768; 16..1048576, below contextWindow); a release can lower it, never raise it
        runawayRetry:                # D60: what the one retry of an answer that did not end changes in the request; all optional
          temperature: 0.7           #   (0, 2]; default 0.7; used when the release sets none, a release's own temperature above 0 is kept
          presencePenalty: 0.5       #   [0, 2]; default 0.5; sent to OpenAI-compatible providers only (the other adapters have no such field)
          # keepSampling: true       #   the retry repeats the request unchanged (a server that decodes greedily then loops again)
        context:                     # all optional; the defaults below are derived from the window
          waterMarkShare: 0.6        #   (0.2, 0.9]  above this share of the window older content is shortened further, oldest first
          hintShare: 0.8             #   (0.3, 0.95] above this share the budget hint tells the model the context is filling
          toolResultBytes: 16384     #   the most of one tool result the model is given; default window/8 in bytes, within 4 KiB..64 KiB
          keepToolResults: 6         #   the newest tool results (and the calls that asked for them) that are shown whole; default 6
          oldResultBytes: 1200       #   an older result longer than this is shown as head and tail; default 1200 at 131,072 (scaled, 512..4096)
          argumentBytes: 1200        #   the same for a string value in an older tool call's arguments; default oldResultBytes
  - {name: claude, kind: anthropic, baseUrl: https://api.anthropic.com, apiKeyFile: /run/secrets/anthropic,
     idleTimeoutSeconds: 60,        # D46: a response silent this long between two reads is cut and counts as a transport error (default 60)
     retry: {attempts: 3,           # D45: requests in all per candidate model before the next candidate or failure, 1..10 (default 3; 1 = never retry)
             backoffSeconds: 1,     #      the wait before the first retry, doubling after that, with jitter (default 1)
             maxBackoffSeconds: 20, #      cap of a computed wait (default 20)
             maxRetryAfterSeconds: 60},     # a provider's Retry-After above this is not waited for (default 60, at most 600)
     tracePropagation: false}       # D57: send the W3C traceparent of the run's trace to this provider (default: yes only for external: false)
gateways:
  - name: edge
    endpoint: https://mcp.example.com/mcp
    auth: {mode: delegation, tokenEndpoint: https://idp.example.com/realms/idp/protocol/openid-connect/token,
           clientId: idp-host, clientSecretFile: /run/secrets/host-client, audience: https://mcp.example.com/mcp, actorToken: true,
           sessionBound: true}   # D38: a run renews its credential until the user signs out (Keycloak: client attribute
                                 # standard.token.exchange.enableRefreshRequestedTokenType = SAME_SESSION, also on the caller's client)
    externalTools: ["web__*"]    # D44: patterns (path.Match) of the tools whose calls send content outside the enterprise; a release that may
                                 # call one (or allows "*") is screened against files.externalModelCeiling like one that may use an external
                                 # model: files and CMI context entries above the ceiling, or without a valid level, are not given to the run
                                 # D48: the same for a run whose release can delegate to a sub-agent that qualifies (at any depth D22 allows), or
                                 # to a remote A2A agent, or to a sub-agent whose release cannot be read; the events' "via" names which one
                                 # D51: the list is for OUR OWN outward tools (web__*). A tool of an external upstream is outward without being
                                 # listed: the gateway marks it in tools/list (_meta "io.idp.telos/external": true), and the HOST reads the marker
                                 # (only that key, only the boolean true) when a run is created, with the caller's credential, and again each turn
    confirmTools: ["web__web_open_url"]   # D44: patterns of the tools whose calls always wait for the member, whatever the release says
    dataTools: ["fin__shipment_profit"]    # D300: exact names of the tools a surface release may read data from (none by default; no patterns)
    neverResendTools: ["sandbox_write*"]  # D47: patterns of the tools whose call that was in progress when a worker stopped is never sent again, whatever
                                          # the gateway's annotations say (see below)
    parallelCalls: 4             # D53: how many calls of one step that only read (the gateway lists readOnlyHint true) run at once toward this gateway;
                                 # 0 is the default (4), 1 runs every call one at a time as before, at most 32; this is the number of requests one
                                 # run's step may have in flight at the gateway, so the gateway and the upstreams behind it must take that many
    sequentialTools: ["db_*"]    # D53: patterns of the tools that never run beside another call although the gateway lists them read-only
                                 # (an upstream with a rate limit, reads that share a cursor); not neverResendTools, which is about repeating a call
    publicResultTools: ["web__*", "browser__*"]   # D347: patterns of the tools whose RESULTS are public web content; a call of any other tool is an internal one
                                 # (not externalTools: a connector sends content out and may return private data). "*" is refused at start
    guardedTools: ["browser__*"] # D347: patterns of the tools that are held once a run has read internal data; needs publicResultTools
    afterInternalTools: ["browser__browser_open", "browser__browser_navigate", "browser__browser_snapshot", "browser__browser_link", "browser__browser_extract", "browser__browser_close"]
                                 # D347: the guarded tools such a run may still call: exact names only, each matched by guardedTools; one that is on no list is refused.
                                 # Those that take an address belong in confirmTools
files:     # D43, D44: what may reach a model or a tool outside the enterprise (providers are external unless they say external: false)
  externalModelCeiling: internal   # public | internal (default) | confidential | restricted
  tenants: {}                      # per-tenant overrides, by tenant id
runs:      # D320: how much of a tenant's concurrent runs (its policy's maxConcurrentRuns) one owner may have; IDP_HOST_OWNER_RUN_SHARE overrides it
  ownerShare: 0                    # percent, 0 to 100; 0 (default) = no limit per owner; leave it off where one identity stands for many people (see below)
cmi:   # optional (ADR-0001 D32): releases with context.cmi = true resolve a ContextPackage here at run creation
  endpoint: https://cmi.example.com
  auth: {mode: delegation, tokenEndpoint: https://idp.example.com/realms/idp/protocol/openid-connect/token,
         clientId: idp-host, clientSecretFile: /run/secrets/host-client, audience: idp-cmi}
  remember:   # optional (ADR-0001 D33): after a COMPLETED run of an agent with context.cmi = true, append one episodic memory to the CMI
    enabled: true
    source: idp-host        # the CMI source name, registered in the CMI first (default idp-host)
    ttlDays: 30             # validUntil = completion + ttlDays (default 30, 1..3650)
    sensitivity: internal   # public | internal | confidential | restricted (default internal)
    maxChars: 1500          # the user message and the answer are each cut to this many characters (default 1500, 1..8000)
    auth: {mode: static, apiKeyFile: /etc/idp/cmi-writer.key}   # the WRITER identity (CMI role cmi-writer); required when enabled; static | delegation, same shape as cmi.auth;
                                                                # a static key file is read on every write, so a refreshed token is picked up
```

**一步里只读的调用同时执行（ADR D53）。** 模型在一步里要求几个工具调用时，**连续的**、都是自动的（没有待确认、没有被拒、不是调用者的工具、不是子 agent）、且网关现在列出为 `readOnlyHint: true`（只幂等不算，没有标注不算）、运维没有在 `sequentialTools` 里点名的网关调用（和 HOST 自己的 `resource__read`）构成一组，同时执行，最多 `parallelCalls` 个在途（网关条目下，缺省 4，1 即关闭、与以前逐字节相同，最多 32）；其余的调用照旧一个一个按顺序执行。线程与事件日志里的工具消息仍按调用的顺序，不论谁先做完（每个回答在它与它之前的都完成时立刻落库）；一个调用失败不影响同组的别的调用；期限、取消、停止到达组里每一个调用（在途的记为被打断，没开始的记为 not run 或留给下一个 worker）；worker 死在组的中间，接手的 worker 对 `EXECUTING` 的只读调用照 D47 重发。`sequentialTools` 不是 `neverResendTools`：前者说"这个工具不与别的调用同时执行"（上游有限流、读共用游标），后者说"worker 死时它做到一半不要再发"，两者互不蕴含。**部署要知道：** 同时在途的请求数是 `parallelCalls`，网关（idp-mcp 对平台客户端缺省没有限流）与上游要承受得住；idp-web 的 PDF 读取只有 `IDP_WEB_PDF_CONCURRENCY`（缺省 2）个槽，满了等 2 秒就回 `pdf_busy`，所以要么把 idp-web 那个网关的 `parallelCalls` 设成不超过槽数，要么提高槽数并把 Pod 的内存上限跟着调。**今天的任务里这几乎省不下时间**：本机模型上 637 步里 634 步只要求一个调用（见 ADR D53）。

**模型的上下文窗口（ADR D52）。** 要让长任务不撞窗口，部署必须给用到的每个模型配 `contextWindow`（provider 条目下的 `models[]`，键是 `provider` 名加发布件里的模型名）。配了以后：HOST 每次调用前按 token 估算输入，用上一步模型服务报告的用量校正；估算超过水位（`waterMarkShare`，缺省 0.6）时把更早的工具结果与更早的工具调用参数继续缩短（最老的先缩，一次缩到水位的六分之五以下，之后的步骤里已缩短的不再变长）；超过 `hintShare`（缺省 0.8）时在每步的预算提示里告诉模型窗口已用多少、该收尾；估算说即使缩到底也装不下时，不调用模型，直接以 D40 的消息结束运行。没有 `contextWindow` 的模型一切照旧，与 D40 逐字节相同：三个数字用 16 KiB、6、1,200 字节，参数不缩短，没有提示，也不会在调用前拒绝；这样的模型在窗口满时仍然只能靠模型服务报错（三家适配器现在都认得）。三个阈值的缺省值都按窗口推出，131,072 token 时恰是 D40 的数字；设置放在 HOST 配置而不在发布件里：发布件不能给自己放宽运维定的上限。其余字段的范围见 `internal/config`，写错的值在启动时被拒。平台的 compose（`deploy/compose/e2e.sh` 生成的 `host.yaml`）与 kind（`deploy/kubernetes/kind/kustomization.yaml` 里的 `host.yaml`）目前没有 `models`，要得到这个行为，需要在 `local` 条目下加所用模型的条目与 `contextWindow`。

provider 的 `retry` 与 `idleTimeoutSeconds`（ADR D45、D46）都可以不配：可重试的错误（HTTP 408、429、5xx、传输失败、流静默超时）先对同一个候选模型重试，等待从 1 秒起翻倍、封顶 20 秒、带抖动，提供者的 `Retry-After` 更长时取它（超过 `maxRetryAfterSeconds` 就不等：换下一个候选或失败）；已经流出文字之后不重试；等待随运行的期限与取消结束。设置放在 provider 条目而不在发布件里：限流策略是运维知道的事，发布件作者不应能为自己的 agent 多烧预算。运行的期限与取消也到达进行中的模型与工具调用：期限到了运行在约一秒内以 `RUN_TIMEOUT` 结束，所有者取消的运行在约一秒内（每秒向库询问一次）以 `CANCELED` 结束。

**回退候选（ADR D56，修订 D45）。** 主候选的错误按类别决定换不换下一个候选，不用配置：候选自己的问题换（401、403、404、402、413、额度用尽——HTTP 的 `insufficient_quota` 与 Anthropic 的 "credit balance is too low" 不再重试、立刻换；流里的认证、权限、找不到、额度错误），请求自己的问题不换（其余 400、422、其余 4xx），提供者内容策略的拒绝（`content_policy_violation`、`content_filter`）也不换：把被一家拒绝的内容送给另一家等于绕过它的策略。`context_length` 只换到**配置里 `models[].contextWindow` 更大**的候选（没配窗口的候选不比、不问）。每一步记下失败的候选：步骤行的 `failed_candidates`（只有错误码，迁移 0012）、`model.usage` 的 `failedCandidates`、`model.error` 的 `outcome`（`retry`、`next_candidate`、`stop`）与 `fault`。

**供应商为什么拒绝（ADR D426）。** 供应商答的不是 200 时，事件与步骤行只有状态码（`status_400`）；原因看 HOST 日志的 `model call failed` 那一行：`provider_code`、`provider_param`、`provider_type` 是错误正文里的短名字（`error.code`、`error.param`、`error.type`；Gemini 是 `error.status`），例如 `invalid_json_schema`、`text.format.schema`。供应商没给、或给的不像名字（有空格、超过 80 个字符）就是空；三个都没有而且流里也没说什么，就没有这一行。供应商的原话（`message`）从不记：它可能带着成员的内容。事实提取失败的那一行（`facts not learned`）也有这三项。

**worker 里的追踪（ADR D57）。** 配了 `OTEL_EXPORTER_OTLP_ENDPOINT`（或 `…_TRACES_ENDPOINT`）时，worker 的每个回合是接在创建运行的请求之后的 span（`idp.run.turn`），每次模型请求（`idp.model.call`）与每个网关工具调用（`idp.tool.call`）是它的子 span，属性只有运行 ID、步、提供者与模型、工具名、结果与 D54 的时间，没有提示、参数、结果；没有收集端时什么都不做。运行存着创建它的请求的 `traceparent`（`runs.traceparent`，迁移 0013；运行的表示不变）。`traceparent` 发给网关（外部工具除外，idp-mcp D51）；发给模型提供者**只在** provider 条目 `tracePropagation: true` 时，不写则等于 `external: false`：外部提供者默认不发，因为它标识我们的请求。

**输出上限与不会结束的回答（ADR D60）。** 每个模型请求都带输出上限（`max_tokens`）：发布件的 `model.maxOutputTokens`（或运行选项 `idp.host/maxOutputTokens`）更低时用它；否则用 provider 条目下 `models[].maxOutputTokens`；都没有就用缺省 32,768，**但只在该模型配了 `contextWindow` 时**；有 `contextWindow` 时再不超过窗口减去这次请求（校正后的估算乘 1.05）之后剩下的。窗口未知又没有明说上限时不发 `max_tokens`，与以前逐字节相同。运维给了值，发布件只能调低、不能调高；没给值时 32,768 只是 HOST 的缺省，发布件明说更高的值照准。32,768 是按本机模型的录得运行定的：122 个长运行里 3,769 个有输出的步，99.9 分位 20,507、最长 24,107 token（多数是推理），两次重复循环写了 35,351 与 35,850 token；**这个数不是预算，只防循环**，对这个模型也只比 8 MiB 的流上限早停约 10 秒，真正的变化是下面两条。回答被上限截断、而窗口并不接近满（上限不是被窗口缩小的；输入加上限离窗口不到 1/16 则算接近满；服务端实际生成的不到上限的九成则是它自己的上下文满了）时，错误码是 `output_runaway`，不是 D40 的"窗口满"；流超过 8 MiB 也是 `output_runaway`，不再是 `decode`。它在同一候选上重试一次（不论 `retry.attempts`，至多两次请求；已经流出文字就不重试），重试改变采样：温度 0.7（发布件自己的温度大于 0 时保留）与 `presence_penalty` 0.5——Strata 没有 `sampling` 配置时是贪心解码，同样的请求会再循环一次；`runawayRetry.keepSampling: true` 关掉这个改变。两次都不结束，运行以 `MODEL_ERROR` 结束，消息写明 `output_runaway`、上限与来源、请求数；被截断的回答带的工具调用一个也不执行（D55）。事件 `idp.host/model.error {…, code: "output_runaway", outcome, limit, completionTokens}`、`idp.host/model.retry {…, temperature, presencePenalty}`，`model.usage.attemptTimings[]` 里每次尝试的 `completionTokens`。**要得到循环防护，给用到的模型配 `contextWindow`（缺省 32,768，按窗口钳制）或 `maxOutputTokens`（明说的值，窗口未知时照发）**；两者都没有的模型行为与 D60 之前相同（不发 `max_tokens`，只有 8 MiB 的流上限，超限现在是 `output_runaway` 并重试）。平台的 compose 与 kind 目前没有 `models`。

**被输出上限截断的回答（ADR D55，修订 D40）。** 回答因输出上限或窗口被截断时，它带着的工具调用一个也不执行（参数哪怕恰好是合法的 JSON），存下的会话只留已说出的文字，运行以 `MODEL_ERROR` 结束，消息与事件 `idp.host/model.cutoff` 说明原因。

**worker 中断时进行中的工具调用（ADR D47，修订 D3）。** worker 停止或崩溃时，HOST 分不清"已经执行完但结果丢了"和"根本没发出去"，所以接手的 turn 对记为 `EXECUTING` 的网关工具调用只在重发无害时才重发：网关现在列出的该工具带 `readOnlyHint` 或 `idempotentHint`（`tools/list` 的 `annotations`），且没有被网关条目的 `neverResendTools`（模式语法与校验同 `externalTools`，匹配即永不重发，不看标注）点名。其余调用（没有标注、标注为假、网关已不再列出该工具、任何子智能体调用）不重发：模型收到一条工具错误，说明调用被中断、结果未知、可能已经做了也可能没有、重做之前先核实；运行的事件流记 `idp.host/tool.interrupted {toolCallId, tool, resent, reason}`（`resent: true` 的是被重发的那次重复；`reason` 为 `worker_stopped`，期限与取消打断的调用为 `deadline`、`canceled`），指标 `idp_host_tool_interruptions_total{resent, reason}` 同样计数。助手消息与它的工具调用记录在同一个事务里写入，工具调用的最终状态与它的工具消息也是；旧数据里缺的记录或工具消息，续跑时补建并照常执行。收到 SIGTERM 的 worker 不再认领运行，进行中的调用（模型调用、工具调用、远程智能体调用）做完，不开始任何新的调用，在下一个边界把运行交还（运行仍是 `RUNNING`，下一个 worker 立刻认领，不等租约过期）；超过 `IDP_HOST_STOP_GRACE`（缺省 `20s`；必须小于平台的终止宽限期：Kubernetes 清单的 `terminationGracePeriodSeconds` 为 30 秒，compose 的 host-worker 为 `stop_grace_period: 30s`）仍在进行的才被中断；`0` 表示立即中断。

`cmi.remember` 是纯配置：运营方打开后，**所有** `context.cmi = true` 的 agent 都会被记住（契约不变；按 agent 退出需要改契约，见 ADR D33）。写入在运行终态之后异步进行，失败只记日志并计入 `idp_host_memory_writes_total{outcome}`（written / replayed / rejected / failed / auth_failed / no_credential；`facts` 另有 fact_created / fact_updated / fact_unchanged / fact_stale / no_facts / extract_failed，以及 extract_truncated：到了输出上限，答案的 JSON 没写完，D345；正在被擦除的是 refused_erasing / skipped_erased），绝不影响运行。提取的那次模型调用另有三个自己的指标（ADR D346）：`idp_host_extraction_calls_total{outcome}`（`answered`：供应商答了，答案后来怎样看上面那个；`error`：调用失败，含超时）、`idp_host_extraction_tokens_total{kind}`（`prompt`、`completion`、`reasoning`，后者是 `completion` 里花在思考上的部分；供应商报了才有，失败与被切断的调用不计）、`idp_host_extraction_seconds`（直方图）。它们不在 `idp_host_model_*` 里，也**不计入租户的每日 token 预算**。

**不能交付的运行不提供交付工具；交给成员的文字过护栏；循环止损（ADR D148–D155）。** 子运行与没有 `idp.host/delivery` 的运行不会拿到带 `idp-delivery` 属性的工具；被强行调用时得到"这个运行不能交付文件。在回答里写明工作区号和文件路径，交给调用你的一方；不要再调用这个工具。"D41 的收尾只在能交付、且工作区里有没交付的文件时才只留交付工具。工具参数里 `format: idp-member-text` 的属性在调用前过禁用模式，命中就拒绝调用，不改写。同一工具以同一种方式（工具、类别、代码；开放世界的工具另加参数）失败，第 3 次在结果后附提示，第 5 次撤下这个工具（累计 8 次失败也撤下），运行继续；429、5xx、超时、容量不足、打断、确认与拒绝不计，策略拒绝计入。计数每轮从已存的工具消息重建。事件 `idp.host/tool.loop {tool, class, code, count, action: advise|withdraw}`，不带错误原文。失败算不算数只看结构化信号（RPC 的 HTTP 状态、`structuredContent.errorCode`、HOST 自己的超时），从不看文字；信号与提示存在消息的 `host` 注记里（API 不输出），提示在不可信的结果之后、包装之外。开放世界的工具另有"同一（类别，代码）12 次"的上限，不被 8 次总数撤下。契约不变（1.16.0）。 暂时性的失败（网关 5xx/429、超时、连接断开、`capacity`/`rate_limited`/`busy`）不算失败，但连续 3 次附提示、连续 8 次撤下；所有工具都撤下后请求带 `tool_choice: none`（OpenAI 兼容、Anthropic、Gemini），表达不了的适配器在模型连续 3 次调用已撤下的工具后结束运行（失败码 `TOOL_LOOP`）。带 `idp-member-text` 的工具，调用里每个字符串都按原文与渲染后的样子过禁用模式。

**网关标出的外部工具（ADR D51）。** 合作方上游的工具不必再抄进 `externalTools`：idp-mcp 在 `tools/list` 里给这类工具的 `_meta` 标 `"io.idp.telos/external": true`，HOST 只读这一个键、只认 JSON 布尔 `true`，别的值与别的键都不算，当作与运维列出的对外工具一样：创建运行时（用调用者自己的凭据，每个网关至多一次 `tools/list`，超时 `CatalogueTimeout`，缺省 8 秒）发现发布件允许这样的工具，附件与 CMI 上下文按上限筛，`via` 写明是网关标记的哪些工具；读不到网关的目录按对外算；运行时结果按 `wrap`、引用记为来源、子 agent 同一规则。创建时没有筛过、而网关事后才把被调的工具标为外部的运行，那次调用被拒（`idp.host/tool.denied`，`marked: true`），运行继续。`externalTools` 仍用于我们自己的对外工具（如 `web__*`）。契约不变。

**知识检索工具、引用编号与问题改写（ADR D65–D68，契约 1.12.0，KB8）。** 发布件的 `context` 增两个开关。`tools` 按名字开启 HOST 自己的内置工具（不经网关，同 `resource__read`）：`knowledge__search {query, entities?, asOf?, knowledgeBases?, docTypes?}`、`knowledge__read {documentId, locator?}`（页、幻灯片、标题路径、工作表加范围，各取其一）、`knowledge__find {documentId, text}`；它们要 `context.cmi = true`，`toolExecution: caller` 的运行没有。参数严格校验（键名、类型、长度、列表至多 8 项），错误只告诉模型 HOST 自己的话（404 = "not found or not visible"）。每次调用向 CMI 取一个密封的包，条目带本次运行内连续的引用编号（运行开头那个包的知识条目是 `[1]…`，工具接着往下编；计数器从运行的事件里读，所以接手与恢复不重编），每个包记一条 `idp.host/context.package {packageId, tool, query | documentId+locator | documentId+text, itemCount, firstIndex}`；`contextPackageId` 仍是开头那个包。结果照常包成不可信内容（发布件写 `toolResults: off` 也按 `wrap`，记 `guard.raised`），带对外工具或可能用外部模型的运行按创建时记下的敏感上限筛选，扣下的记 `idp.host/context.withheld`（`source: knowledge_tool`）；结果受 D40 的大小限制，在条目边界截断，只给显示出来的条目编号。CMI 以成员的身份调用：委派模式下创建运行时换得的成员令牌（`cmi.auth.sessionBound` 时带会话内续期用的 refresh token）加密存在运行里（迁移 0014），运行结束时清除；没有成员令牌的委派运行不会改用 HOST 自己的密钥。`rewrite: model` 时，线程里已有前文的运行在开头那次解析之前，由发布件自己的模型经 HOST 受管的模型调用（低思考强度、输出上限 128 token、总时限 `IDP_HOST_REWRITE_TIMEOUT`，缺省 8 秒）把最后一问改写成一句不依赖上文的话，答案必须是非空的一行、至多 300 个字符，否则以及失败、超时都用原话；实际的查询记在 `idp.host/context.rewrite` 与 `context.resolved` 的 `query` 里。缺省 `off`，行为与以前相同。三个工具只给成员：主体持有 `IDP_HOST_MEMBER_ROLES`（逗号分隔，缺省空 = 谁都没有）里至少一个角色、不是 A2A 对端、CMI 以委派接入时才保存成员令牌并提供工具；`providers[].reasoningEffort: true` 的提供者才收到改写的 `reasoning_effort`。

**运行中插话（ADR D400–D406，契约 1.25.0，只增不改，迁移 0023）。** `POST /v1/runs/{id}/messages`，头 `Idempotency-Key`（必填，1–128 个字符），体 `{"content": "…"}`（1–16,000 个字符，不收别的字段）：运行的属主本人（管理员也不行，一律同一个 404）在运行进行中对它说一句话。202 `{messageId, runId, state: "waiting", createdAt}`；同一个键、同样的内容再发是 200，说这条消息现在怎样了（`waiting`、`delivered` 带 `step`、`undelivered`），运行结束以后也照答。消息在下一步开始时进线程（`role: user`，`kind: "interjection"`，id 就是 `messageId`）、进那一步的模型请求；它不是确认，不改变等着确认的调用，不转给子智能体，不叫醒父运行，也不延长时限、步数与 token 上限。模型正好写完最后一个回答时，运行不结束，接着走一步去读它（还有步数时：有工具的要两步，没有的一步）；与结束抢先后由运行那一行的锁定，要么送达，要么发送方得到 `RUN_ENDED`。409：`CONFLICT`（同一个键、别的内容）、`RUN_ENDED`、`RUN_ENDING`（已要求取消、过了时限、已在最后一步，或收尾步（D412）已经开始）、`MESSAGE_NOT_TAKEN`（子运行、流程发起的、A2A、评测、结构化输出、`toolExecution: caller`，文字说明是哪一种）、`MESSAGE_LIMIT`（一次运行累计 20 条）；422 `INVALID`。到运行结束还没送达的，在 `AgentRun.undeliveredMessages` 里（`GET /v1/runs/{id}` 与线程的运行列表），不进线程。事件：`idp.host/message.received {messageId, content, createdAt}`、`idp.host/message.delivered {messageId, step}`；`idp.host/run.sources` 在一次运行里可能出现两次，以最后一条为准。**经 AG-UI 把整段对话重发的调用方要用 HOST 给的 `messageId`，否则插话会在线程里存两份。** 指标 `idp_host_run_messages_total{outcome}`（`received`、`delivered`、`refused`）；日志只有运行号、消息号与字符数。**同一批修好的旧毛病（D406）：** 成员在等确认时停止运行（或等到超时、或父运行在等子智能体时被取消）之后，那段会话的每次运行都会被供应商以 400 拒绝；现在交给模型的视图里，每个调用后面都按次序紧跟一个回答，没有的补一句 HOST 的话，线程本身不改，已经坏掉的会话也因此能用。**迁移 0023 之后，上一版的副本重启会拒绝启动，退回上一版要恢复数据库；备份之后收下的插话会丢。**

**数据流向：读过内部数据之后，受管的工具只去成员逐个确认的地址（ADR D347–D357，契约 1.24.0，只增不改，没有迁移）。** 给浏览器工具用的规则，HOST 只认配置里的名字（上面的三张名单；都不配则什么都不变）。每次运行在创建时存它开始时算不算读过内部数据（`runs.input.internalData`：`clean` 或原因：`attachments`、`context`（`idp.workspace/action` 之外的上下文条目）、`context_refresh`、`execution_ref`、`a2a`、`caller_messages`、`earlier_run`、`parent_run`）；运行中发出一个不在 `publicResultTools` 里的调用就标上（知识工具、子智能体、`resource__read`、前端工具永远算），不管结果如何，每次认领从行里重新做出来，不会消失。已标记的运行里，受管而不在 `afterInternalTools` 上的调用被拒（`tool.denied`，原因 `internal_data_read`），同一条消息里排在内部调用后面的也是。事件 `idp.host/internal_data.read {reason, toolCallId?, tool?}` 只由给了受管工具的运行写。受管工具的 `confirmation.required` 带 `internalDataRead` 与 `addressOrigin`（`member`、`page`、`internal`、`agent`：这个地址是谁写的）；已标记的运行里 `agent` 与 `internal` 的地址至多请求 10 次确认，之后以 `address_limit` 拒绝。指标：`idp_host_internal_data_read_total{reason}`、`idp_host_internal_data_refused_total{reason}`。发布件 `context.package: off`：知识工具照用、创建时不取上下文包，这样的运行先上网、后查知识库才成立（与 `onError`、`onStale`、`rewrite: model`、`maxTokens`、`kinds` 不能同写，要有 `tools`）。**运营要知道：** 升级之前的线程没有存过这个值，一律按已标记，成员要自由翻页得开一段新对话；先升 HOST，再在网关登记浏览器工具；规则只管受管的工具——已标记的运行照旧能在联网搜索的查询词里写任意文字、调用能写的连接器与远端智能体，所以能写的连接器要么进 `confirmTools`，要么不配给带浏览器工具的智能体。

**每个值是谁写的（ADR D424，契约 1.26.0，只增不改，没有迁移、没有设置）。** 受管工具（`guardedTools`）的 `confirmation.required` 另带 `argumentOrigins`：参数里每个非空的字符串一个来历，键是指向 `arguments` 的 JSON Pointer（`/fields/0/value`），值是 `short`（不足 4 个字符，说不出来历）、`internal`（内部结果或运行的上下文里有，最先判）、`member`（成员写过）、`page`（公开网页上有，而且在那之前模型没有写过）、`agent`（都没有）。比的是整个数、整个词；内部结果里 JSON 的转义（`\u5f20`、`\n`）读出来再比。不止 512 个字符串、指针合计超过 64 KiB、或线程太长（约 32 MiB 的文字）时整个键不给，展示它的一方按"看不出来历，请当心"写。它说的是这段文字在哪里有，不是可不可以给出去；换了写法的值（`8,841`、大小写）与几段拼起来的值是 `agent`。

**引用编号：HOST 是一个线程里唯一给 `[n]` 的一方（ADR D70–D85，契约 1.13.0）。** 一个线程一个计数器（`citation_counters`，迁移 0017，键是根运行的线程）：线程里的后续运行、各运行的子 agent、孙 agent 共用它，模型读到的整个线程里一个号只指一样东西；**迁移 0017 要停机**（回填要读每一条工具结果，见 ADR 与 RUNBOOK 的说明）；知识条目（运行开头那个包、`knowledge__*` 工具、`onStale = refresh`）与网页来源都从它取号，树里唯一、按分配顺序递增、没有空洞。取号与写工具调用的答案在同一个事务里（`Store.AnswerCited`）：先锁计数器那一行（只有这一行）、再锁自己的行，用计数器的值做出答案，计数器移动答案用掉的个数，一起提交；所以并行的工具调用、同时跑的几个子 agent、接手与恢复都不会重号，也不会因崩溃留下空洞。**网页结果**：idp-web 自己的 `[n]` 不交给模型；HOST 把每个来源那一块开头的号换成 HOST 的号（`run.RenderWeb`），其余方括号里的数一律写成 `⟦n⟧`（页面或文档里的"[3]"、假的引用列表都冒充不了 HOST 的号，知识条目的标题与摘录同样处理）；idp-web 编号到 HOST 编号的对应记在来源表的 `webN` 与事件 `idp.host/citations.numbered` 里；同一个地址再读沿用原号；没有结构化引用的结果原样交给模型、不编号，记 `idp.host/citations.unnumbered`。idp-web 声明了 `outputSchema`（它的 D34），结构化结果带齐文字所说的一切：HOST 按每回合 `tools/list` 钉住的模式校验，有效就**由结构写出模型读到的文字**（`StructuredWeb.Render`：`ref`、`published`、摘录、正文、`nextOffset` 与截断、`notice`、PDF 信息，不可信字段清洗并中和），idp-web 的文字完全不读；没有有效结构（旧版 idp-web、别的类似网页的工具、结构不符）才走文字改写的退路，事件 `idp.host/citations.numbered` 的 `render` 与 `structure` 说明走了哪条、为什么（D71 修订）。D40 的 16 KiB 管的是 HOST 写出的文字，不是原始结果；满尺寸的读取（原始结果约两倍大）各处的上限都放得下。D49 的核对对整棵树一组有效的号：编号小于根计数器的都是树里给过的，子 agent 引用父运行的号、父运行引用子 agent 回答里的号都有效。**运行的表示**：`AgentRun.sources`（与事件 `idp.host/run.sources`）仍只有网页来源、`url` 必需，`n` 是 HOST 的号，可选 `webN`；知识来源在新的可选数组 `knowledgeSources`（`n`、`title`、`documentId`、`where`、`source`、`cited`），消费者按 `n` 合并；`unlistedCitations`（回答引用了、线程给过、但两个列表里都没有的号）与 `unverifiedCitations`（没人给过的号）分开。编过号的运行里，页面、文档、文件与远端 agent 的文字里的 `[n]`、`\\[n\\]`、`【n】`、`[**n**]` 等一律写成 `⟦n⟧`（本地子 agent 的回答不动），中和之后再受 D40 的 16 KiB 限制；同一个地址或同一段文档再遇到沿用原号；模型发回的带 `⟦n⟧` 的标题在送去 CMI 前还原成 `[n]`；文字改写的退路遇到任何歧义就列出来源表而不改写。网关凭据的租约带随机令牌、只由取得它的运行归还。**网关凭据**与 CMI 成员令牌同一个做法：子运行不再复制，`runs.credential_ref` 指向根运行，续期单飞（持有者那一行上的租约、比较并交换、续期期间不持任何行锁、数据库时钟、先锁持有者），代码是同一份（`sharedcred.go`）。没有知识工具也没有对外工具的发布件读到的文字与以前一字不差。

**运行的来源与引用核对（ADR D49，契约 1.11.0）。** 发布件的工具匹配网关的 `externalTools`（D44）时，HOST 读它的结果里的 `structuredContent.citations`（`{n, title, url, fetchedAt?, sha256?}`），把校验过的条目记成本次运行的来源：编号唯一、至多 100 条、只存标题与地址（不存摘录与页面正文）、标题是不可信的文字，只作数据保存和展示，不会进入任何模型请求；本地子 agent 找到的来源也记入父运行。运行完成时，HOST 在最终回答里找 `[n]`（`[1][2]`、`[1, 2]`；Markdown 链接、代码、`[x]`、`[2026]`、`[1-3]` 都不是引用），在来源里的记 `cited: true`，不在的列入 `unverifiedCitations`；只标记，不拦截、不改回答；既没有对外工具也没有来源的运行不检查。运行的表示（`GET /v1/runs/{id}`、线程的运行列表、`subruns`）多出可选的 `sources`（按 `n` 排序）与 `unverifiedCitations`；运行结束时事件流里有一条 `idp.host/run.sources`（完整列表与丢弃、冲突的计数）。没有新的设置；存储在迁移 `0010_run_sources.sql` 的表 `run_sources`（按租户的行级安全）。

**思考强度、结构化输出与活动事件（H1–H3，ADR D127–D135，契约 1.16.0，只增不改，迁移 0019）。** 发布件的 `model.effort`（`off`、`low`、`medium`、`high`，不填是供应商缺省）只由发布件设定，带工具的发布件要填不是 `off` 的档位，每个候选都得能在带工具的请求里思考：供应商本来就接受两样一起要（`openai-responses` 种类，D333，见下），或者声明了 `reasoningRoundTrip`、由 HOST 把先前的思考传回（D174，见下）；有一个候选两样都不行，编译与批准时是 422，并指出是哪个候选，运行自带的前端工具与 `toolExecution: caller` 同样判断（OpenAI 的 Chat Completions 自己就拒绝带工具又指定强度的请求，见 D326：`openai` 种类的候选不填强度，用供应商的缺省）；每个模型对应什么请求，是部署配置里 `providers[].models[]` 的请求片段（`match` 用 `path.Match` 模式，`effort.<档位>` 深合并进请求体，`effortFallback` 为 `nearest`（缺省）或 `none`，`dropParams` 是带片段时不发的顶层参数；片段不能设 `model`、`messages`、`tools`、`tool_choice`、`stream`、`response_format` 等）。旧的 `reasoningEffort: true` 等于四档的 `reasoning_effort`（`off` 发 `none`，真正的关；老的推理模型不收它的运维按模型写片段；它给没有自己 `effort` 的模型条目补上，也是没有条目匹配的模型的缺省）；它与某个条目自己的 `effort` 并用启动失败。问题改写（D66）现在要 `off`。usage 事件增 `reasoningTokens`（OpenAI 兼容读 `completion_tokens_details.reasoning_tokens`，Gemini 读 `thoughtsTokenCount`）、`effortRequested`、`effortApplied`。发布件的 `output`（`{format: json, schema, delivery: message|activity, activityType, maxBytes, maxDepth, maxAttempts}`）让答复必须是符合 schema 的一个 JSON 值：schema 是 JSON Schema 2020-12 的可移植封闭子集（契约 `Output` 逐条列出，共用的正反向量在 `internal/structout/testdata/vectors.json`），不读任何 URL；校验由 HOST 自己的受限解释器做，带工作预算（缺省 500 万个工作单位，配置 `structured.validationBudget`；超出是 `stage: budget`），第三方库只留在测试里当对照；只有 `openai` 与 `openai-responses` 两个种类的适配器按部署配置 `structuredOutput`（`mode: none | json_object | json_schema`，`strict`，`drop`，`inlineRefs`，`limits`）约束供应商，Anthropic、Gemini 与 harness-worker 只在提示词里附 schema 的说明；`strict: true` 时，视图里有 `const` 或 `enum` 而没有写类型的地方补上由值得出的 `type`（ADR D425：OpenAI 的严格模式缺了就答 400），不开则一字不加；编译与批准时对每个候选算出供应商视图并按 `limits` 检查。HOST 总是按完整 schema 校验：解析一次，校验与护栏看同一棵树，交付与存储的只是重新编码的字节；不合格时发 `CUSTOM idp.host/output.invalid`（只有阶段与位置），至多再换一个候选，各次用量相加，不通知路由器，最后 `RUN_ERROR` 的 `code` 为 `OUTPUT_INVALID`。结构化的 agent 没有任何工具、不能作为子 agent、不做 D33 记忆；`delivery: activity` 发 `ACTIVITY_SNAPSHOT`（`{type, messageId: "act_<runId>", activityType, content, replace: true}`），线程里存一条 `kind: activity` 的助手消息，经 A2A 调用返回 422。H4 的处理器接口是 `harness.OutputProcessor`：只返回事件，线程里的内容在它运行前就已定下。

**界面结果处理器（H4，ADR D297–D310，契约 1.19.0，只增不改）。** 发布件的 `output.surface {catalog, spec, currency, sources: {shipment_profit: {tool}}, session}`（此时 `schema`、`activityType` 不写，`delivery: activity`，`tools.gateway` 必写、`tools.allow` 为空）让模型只交组件图；HOST 在模型之外、带成员的委托凭证调数据工具，用 `third_party/idp-eii`（逐字节副本，`bash third_party/update-idp-eii.sh ../idp-eii <提交>` 更新）绑定，发一条 `ACTIVITY_SNAPSHOT`（`activityType: a2ui-surface`，`messageId: eii_<32 位十六进制>`）和 `idp.host/surface.bound`。业务数据只在这条事件里，不进任何模型请求、线程消息或记忆。数据工具要同时满足：运维在 `gateways[].dataTools` 里写了全名；网关列出 `readOnlyHint: true`、显式的 `openWorldHint: false` 和可编译的 `outputSchema`；不是外部工具、交付工具，不要确认，输入里没有文件或成员文字。失败代码 `surface.source_unusable`（运行开始时，不调模型）与 `surface.fetch_failed`；`output.invalid` 新增阶段 `graph`、`bind`。界面答复由 EII 的检查按生成的 schema 校验，不用 HOST 的通用校验器，所以 `structured.validationBudget` 与它无关（HOST 的解析、大小与深度上限、护栏照旧，D311）。评测运行只检查不取数（`idp.host/surface.checked`）。调用方消息 id 不能用 `eii_` 开头。**币种与小数位（契约 1.20.0，D312）：** 快照的 `content` 是 `{a2ui_operations, currency, minorDigits}`，金额是最小单位整数，小数位按 `minorDigits` 移（CNY 2、JPY 0、KWD 3）；两个键都有或都没有（1.20.0 之前保存的事件没有），由 EII 按发布件的 `currency` 写入，HOST 不改事件。支持的币种是 EII 的 `catalog/currencies.json`；表外的币种在编译发布件时拒绝（422）。

**界面数据的刷新与成员改参数（H8，ADR D313–D319，契约 1.21.0，只增不改，迁移 0022）。** `POST /v1/runs/{id}/surface/refresh`，体 `{"set": {"/targetPct": 41}}`：运行的属主本人（管理员也不行，一律同一个 404）让 HOST 用存着的组件图重新取数，同步返回 `{snapshot, bound, asOf}`，至多 45 秒（转发方的超时要更长）；`GET /v1/runs/{id}/surface` 返回最近一次的，从没刷新过 404。不建运行、不调模型、不写线程消息，成员设的值进不了模型。`{}` 沿用先前设的值，`null` 取消。能设的路径与范围在 `idp.host/surface.bound` 的 `inputs` 里，`refresh: true` 说明能刷新，两个键都没有就按只读处理。凭证是调用者此刻委托的，只在内存里。拒绝：409 `surface.refresh_unavailable`（发布件已不是智能体当前的，等等）、409 `surface.source_unusable`、422 `surface.set_invalid`、429（每成员每分钟 20 次，**按副本计，N 个副本是 N×20**；同时最多 2 个界面，另外每个副本里同时最多 2 个请求）、403、502 `surface.fetch_failed`、409 `superseded`、410。结果存在 `surface_refreshes`（每个运行一行，覆盖写），随会话删除与主体擦除清掉；成员失去数据访问权之后，存下的那份仍读得到。指标 `idp_host_surface_refresh_total{outcome}`；不记审计（D319）。**迁移 0022 之后，上一版的副本重启会拒绝启动，退回上一版要恢复数据库。**

**创建运行的上限与每个成员的份额（ADR D320–D322，契约不变，没有迁移）。** 租户策略 `maxConcurrentRuns`（缺省 10）管整个租户；部署配置 `runs.ownerShare`（环境变量 `IDP_HOST_OWNER_RUN_SHARE` 优先，API 与 worker 都要设）再限制**一个属主**最多占其中百分之几：上限是 `ceil(租户上限 × 份额 / 100)`，至少 1；`0`（缺省）不限，租户上限为 0 时也不限。子运行算在父运行的属主名下；评测运行和它下面的子运行都不算。超过时 429 `QUOTA_EXCEEDED`，"the member's limit of N concurrent runs is reached"；子智能体的委派超过时照旧变成工具错误 "delegation refused"。数和插入是一步（每个租户一把事务级的锁）：并发的创建不会冲破上限；排队超过 5 秒是 503 `UNAVAILABLE`，稍后重试。

**整棵运行树的 token 上限与结构化委派（ADR D410–D412、D420–D422，契约 1.25.0，只增不改，迁移 0024）。** 发布件 `limits.maxTokensPerTree`，没写就用租户策略的 `maxTokensPerTree`，都是 0（缺省）不限：一次运行和它下面所有子运行一起最多用多少。到了上限，没委派过的运行以 `BUDGET_EXCEEDED` 失败；委派过的得到一次收尾步，没有工具，用手头已有的写出回答，然后结束；新的委派得到工具错误 "delegation refused: the task's token budget is used up; go on with what you have"。这是软上限（并行的子运行各自可能多跑一步），远端 A2A 智能体用了多少不知道、不计。`PUT /api/v1/policy` 是整份替换：不带这一项就归零。`subagents[].brief: structured`（缺省 `text`，一切照旧）让父智能体用 `goal`、`context`、`boundaries`、`expected` 四个参数交代任务，HOST 排成固定标题的一段文字交给子智能体，回来的结果后面跟一条 HOST 写的注记（完成与否、步数、调用数、失败数）；子运行失败时也带回它最后写下的文字与来源。**迁移 0023 与 0024 必须同时发**：先有 0024 的库会跳过后来的 0023；退回上一版要恢复数据库备份。

**创建运行等多久（ADR D328–D330，契约不变，没有迁移）。** 创建运行的请求里对外的调用——换网关与 CMI 的令牌、读每个网关的工具目录、改写问题、向 CMI 解析——共用一份时间：`IDP_HOST_CREATE_BUDGET`，缺省 `20s`，要大于零，否则启动时拒绝。每一项仍有自己的上限（换令牌 10 秒、目录每个网关 8 秒、改写 `IDP_HOST_REWRITE_TIMEOUT` 8 秒、解析 10 秒），再被剩下的时间截短。用尽时：换网关令牌照旧是 403 `DELEGATION_REFUSED`，读不到的目录照旧算"会把内容送出去"；到了上下文这一步，`onError: skip` 的运行不带上下文照常创建，`idp.host/context.skipped` 的 `reason` 是 `the time the HOST gives the outside calls of a run's creation ran out`，`fail` 的是 502 `CONTEXT_UNAVAILABLE`。入库不算在内，它最多另等 5 秒（租户的创建轮流进行）。**调用方的超时要大于这两者之和**：idp-workspace 等 30 秒（`targets.host.createTimeout`），调大预算时它也要跟着调。调用方断开时创建随之取消，不留下运行；同一个 `Idempotency-Key` 再发一次照常创建。唯一的例外是断开时提交已经发出：运行可能已经建好，用自己给的 `runId` 去 `GET /v1/runs/{id}` 可以知道。`/ag-ui` 的事件流不受这份时间限制。

**什么时候不要打开份额：** 属主是令牌的 `sub`，份额对每个属主都一样，**没有豁免名单**。一个身份代表很多人的地方不要打开：idp-workspace 的 `static` 模式（所有成员共用一个服务令牌）；作为 A2A 的接收方，对端 HOST 用一个配置好的凭据来委派（它的所有成员在这里是同一个属主）。用客户端凭据的服务（如 idp-eer）最多占到份额那么多。令牌交换模式的部署应当打开，例如 60。

**工具调用的编号（ADR D323–D325，契约不变，没有迁移）。** 编号是供应商写的，HOST 原样保留；同一次回答、同一次运行或同一个会话里已经用过的编号，在写下任何东西之前换成 HOST 自己的 `call_<32 位十六进制>`，消息、记录、事件、结果和发回供应商的历史用的都是同一个。不要从工具消息的编号里推出调用编号：两者按 `toolCallId` 配对，工具消息的编号通常是 `tool_<调用编号>`，但不保证。

**DeepSeek 与思考状态的原样回传（ADR D174–D201，契约不变，迁移 0020）。** 带工具的思考运行，供应商要求把前面每一条助手消息的 `reasoning_content` 原样传回（官方文档：带 `tools` 的请求必须传回，缺了返回 400；不带 `tools` 时传了也会被忽略）。HOST 把供应商返回的思考内容存在 `thread_messages` 的单独一列（用租户自己的密钥封存，租户、会话、消息绑进附加数据），只有运行加载器读它，`ListMessages`、A2A、事件、收件箱、记忆、CMI、日志、追踪都拿不到；按端点（供应商类型加 base URL 的主机）回传，换模型不算换端点，换了端点、回退到别的供应商、调用方自带的助手历史、被丢弃（单条 256 KiB、每条会话 4 MiB，超了整条丢弃不截断）或被注入检测拦下（`guards.input.toolResults: block`）的消息会使会话"断档"：此后带工具的请求用该模型显式的 `off` 片段关掉思考，并在每条会话上记一次 `idp.host/reasoning.unavailable {reason}`，从不发空串或替代内容。对声明了回传的供应商，发布件带工具时要么 `model.effort: off`，要么所有候选都声明 `reasoningRoundTrip: true`（编译与批准时检查，指出是哪个候选）；`thinksByDefault: true` 的供应商，`effort` 留空就等于开着思考；声明了 `reasoningRoundTrip` 的供应商必须写明 `thinksByDefault`（true 或 false，没写启动失败），`thinksByDefault: true` 的每个模型都要有显式的 `off`（任何供应商的 off 都不会被当成最近一档思考的档位：没有 off 条目就什么也不发）。端点身份是类型加 base URL 的协议、主机、端口与路径（网关后面按路径分开的两家不会共用状态）；两个声明了回传的供应商身份相同（同一地址两个名字）启动失败，除非两边写同一个 `stateScope`（供应商的可选字段，写了就以它代替地址作身份，只有写同一个值的共用）。**共用 `stateScope` 就是把思考内容发给每一个共用它的供应商，包括跨越 D43/D44 的边界**：所以共用同一个 `stateScope` 的供应商 `external` 必须相同，不同则启动失败。**一个声明了回传的供应商条目就是一家厂商**：不要把它指向按模型名在几家厂商之间路由的网关，网关后面的每家厂商各写一个条目（各自的路径），否则一家的思考内容会在回退时发给另一家。`maxStreamBytes`（供应商字段，缺省 8 MiB，范围 64 KiB 到 1 GiB）是从一个供应商读一次回答的字节上限；非负载的字节（每块 SSE 行里除了文字、思考、工具调用以外的部分）按每个带负载的块 1 KiB 再加这个上限计，所有行的总量不超过这个上限的 16 倍（D201），真实的 DeepSeek 每个 token 约 300 字节，思考到 65 536 token 要读约 20 MB，**用它请先把 `maxStreamBytes` 调到 32 MiB 以上**。租户策略 `reasoningReplay: off`（`PUT /api/v1/policy`）关掉回传，等于每条会话一直断档；运维清理：`idp-host purge-reasoning [-tenant ID] [-endpoint https://api.deepseek.com]`（用 `IDP_MIGRATION_DATABASE_URL`；`-endpoint` 接受供应商的 URL 或身份 `openai|https://host/path`、`openai|scope:名字`，大小写不拘，别的写法拒绝；打印每个端点清掉了几条；旧的行版本、WAL 与备份里仍有用主密钥派生的租户密钥能打开的封存值，见 D193）。主体访问导出不包含思考内容；删除会话与擦除主体连同这一列一起清掉；没有 `IDP_HOST_CREDENTIAL_KEY` 时不保存思考内容（每条会话都是断档）。示例（核对过官方文档 2026-12-09；上下文窗口 1M，输出上限最大 384K，这里写明窗口和输出上限，不依赖供应商的缺省 64K；模型名写全，不用通配符，旧名 `deepseek-v4-flash` 仍被接受但对应的模型已下线）：

```yaml
providers:
  - name: deepseek
    kind: openai
    baseUrl: https://api.deepseek.com          # 没有 /v1
    apiKeyFile: /etc/idp/deepseek.key
    external: true                             # 外部模型：D43/D44 的上限照样适用，机密包照旧扣留
    reasoningRoundTrip: true                   # 保存并回传 reasoning_content；启动时每个模型必须有显式的 off
    thinksByDefault: true                      # 必须写明（true 或 false）；effort 留空 = 开着思考，每个模型要有显式的 off
    maxStreamBytes: 33554432                   # 32 MiB：思考到 65 536 token 约 20 MB 的行（D198）
    structuredOutput: { mode: json_object }    # 提示词里必须有 "json"（D129 已经这样做）；DeepSeek 只有 text 与 json_object；json_object 加思考文档没确认，按会被拒处理（D188）：带 `output` 的发布件必须 `effort: off`，编译与批准时检查，运行时也一律关思考
    models:
      - name: deepseek-flash
        contextWindow: 1000000
        maxOutputTokens: 65536                 # 显式写出；官方最大 384K（读到 65 536 token 的思考约 20 MB，见 maxStreamBytes）
        effort:
          off:    { thinking: { type: disabled } }                                # 显式的 off：HOST 在断档时用它
          low:    { thinking: { type: enabled }, reasoning_effort: low }          # low、medium、high 必须写 thinking enabled（启动检查）
          medium: { thinking: { type: enabled }, reasoning_effort: high }         # 官方把 medium 当作 high
          high:   { thinking: { type: enabled }, reasoning_effort: high }
      - name: deepseek-v4-pro
        contextWindow: 1000000
        maxOutputTokens: 65536
        effort:
          off:    { thinking: { type: disabled } }
          low:    { thinking: { type: enabled }, reasoning_effort: low }
          medium: { thinking: { type: enabled }, reasoning_effort: high }
          high:   { thinking: { type: enabled }, reasoning_effort: high }
```

只用 `auto` 与 `none` 的 `tool_choice`（具名与 `required` 在思考模式下按"会被拒"处理）。思考模式下 `temperature`、`presence_penalty` 无效，D60 的失控重试因此改为关思考。流的字节上限按负载（文字、思考、工具调用）计，不按 SSE 行计；安全网：声明了回传的供应商对"思考加工具"的请求返回 400 时，同一候选关掉思考重试一次，记 `idp.host/reasoning.rejected`（只按结构判断，不读错误文字）。模型替身 `tests/fixtures/fakemodel` 的 `DeepSeek` 模式按上述规则严格检查（缺了或改了一个字节就 400），`DeepSeekLenient` 关掉检查；它的请求体日志（`BodyLogEnv`）里有回传的思考内容，验收的泄露扫描要排除它或关掉它。compose 里用环境变量 `FAKEMODEL_DEEPSEEK=1`（与 `FAKEMODEL_DEEPSEEK_LENIENT=1`）开启（D189）。

**OpenAI 的 Responses 接口：种类 `openai-responses`（ADR D331–D336，契约 1.22.0 只改描述，没有迁移）。** OpenAI 的模型（gpt-5.5）在 Chat Completions 里带函数工具时不接受写明的思考强度，在 `POST /responses` 里接受。要让带工具的智能体在 OpenAI 上按发布件的 `effort` 思考，供应商条目用这个种类：

```yaml
providers:
  - name: gpt
    kind: openai-responses
    baseUrl: https://api.openai.com/v1          # 请求发到 <baseUrl>/responses；HOST 的客户端不读代理环境变量
    apiKeyFile: /run/secrets/openai
    structuredOutput: { mode: json_schema, strict: true }   # 可选：none（缺省）| json_object | json_schema
    models:
      - name: gpt-5.5
        contextWindow: 400000                   # 与别的种类一样，配了才有 D52 的行为；数字按供应商的文档填
        maxOutputTokens: 32768                  # 这个上限包含思考用掉的 token
        vision: true
        effort:                                 # 可选。四档本来就有：off 发 none，low、medium、high 照发；写了的盖在缺省上
          high: { reasoning: { effort: xhigh }, text: { verbosity: low } }
```

- **思考强度。** 发布件的 `effort` 照发，带不带工具、要不要结构化输出都一样；不填就什么也不发，用供应商的缺省（gpt-5.5 是 medium，会思考）。同一个发布件里只要还有 `openai` 种类的候选，填 `low` 以上仍然被拒绝：那个候选做不到。
- **发布件的 `temperature`：思考开着就不发。** 接口对"思考加温度"答 400，所以只有最终请求里的强度是 `none`（发布件写 `effort: off`）时才发；写了温度而没写强度的发布件，温度不起作用，也不报错。`presence_penalty` 从不发；失控的回答重试时（D60）改为关掉思考，`idp.host/model.retry` 只写实际发出去的参数。
- **请求里有什么、没有什么。** 每个请求都是完整的一份，带 `store: false`（请供应商不要保存这次响应；供应商自己的滥用监测等留存按它的条款，不归这个字段管）和 `include: ["reasoning.encrypted_content"]`；从不发 `previous_response_id`、`conversation`、`background`、`user`、`safety_identifier`、`metadata`、`prompt_cache_key`、`truncation`。`effort` 片段是**允许表**：只能写 `reasoning.effort`、`text.verbosity`、`service_tier`，`dropParams` 只能写 `service_tier`，别的启动失败（`top_p` 也不行：思考开着时接口对它答 400，和温度一样）。`usageInStream`、`maxTokensField`、`reasoningEffort`、`reasoningRoundTrip`、`thinksByDefault`、`stateScope`、`effortFallback`、`runawayRetry.presencePenalty` 是 Chat 的或在这里没有意义，写了启动失败。`max_output_tokens` 小于 16 的抬到 16（接口的下限）。
- **上一步的思考带到下一步，尽力而为。** 供应商把思考加密后交给 HOST，HOST 在同一次认领的内存里留着，下一步放回它所属的消息之前；只给同一个供应商、同一个模型。不进数据库、事件、日志，没有要擦的东西。换了 worker、换了候选、运行停下来等过成员之后就没有了，模型重新想一遍，请求照样有效。单条消息 1 MiB、一次认领 4 MiB，超了的丢弃。带着它们的请求答 400 时，去掉它们、同一个强度再问一次（`idp.host/model.error`，`outcome: retry_reasoning_items_off`），这次认领里不再给这个候选带。租户策略 `reasoningReplay: off` 对它同样有效。
- **长时间的思考。** 空闲超时与别的种类一样，缺省 60 秒，不用为思考调大：模型思考时接口每隔几秒发一次保活（注释行 `: keep-alive` 或类型是 `keepalive` 的事件），量到过一次 302 秒、两万多个思考 token 的请求，最长的静默是 10.6 秒；保活不算回答的内容，只让空闲计时重新开始。放在 `baseUrl` 与接口之间的代理要把它们原样、不缓冲地转过来。
- **给会思考的模型用。** 不认识 `reasoning` 的模型用 `openai` 种类。事实提取（`cmi.remember` 的 `facts`，ADR D345）和问题改写一样要求不思考（`off`），在这个种类上发 `reasoning.effort: none`。**不收 `none` 的模型**对它答 400，每次提取都失败（日志一条警告，指标记 `extract_failed`，运行不受影响）：给这个模型的 `effort.off` 写一个片段，`{ reasoning: { effort: minimal } }` 或 `{ reasoning: { effort: low } }`，或者给提取换一个模型。片段让模型思考的，思考也占提取那 600 个 token 的输出上限；答案因此没写完时指标记 `extract_truncated`，日志里有输出与思考的 token 数。
- **测试。** 模型替身的 `/v1/responses` 按量到的规则严格检查（思考时带温度、上限小于 16、改过的密文、配不成对的调用、`json_object` 时输入里没有 JSON 一词、`strict: true` 的 schema 里有没写类型的地方，都是 400；最后这一条 `/v1/chat/completions` 也查），并且不接受 HOST 答应不发的字段；`deploy/e2e.sh` 用替身时登记第二个供应商 `responses` 走一次工具往返。

**成员附的图片给能看图的模型（ADR D202–D214，契约 1.17.0，只增不改，设计 `docs/adr/image-input-design.md`）。** 成员在附件里附的 PNG、JPEG，经 D43/D44 筛选之后，交给声明了 `vision: true` 的候选去看，放在本次运行的用户消息里、文字之后（data URL：`openai` 种类是 `image_url`，`openai-responses` 种类是 `input_image`）；其他文件仍然不经过模型。字节只在认领期间的内存里：从 Workspace 用附件的查看票据（`viewTicket`）取，经 `internal/imagein` 解码、缩小、重新编码（只剩像素），不进线程、事件、日志、工具调用与运行的 input；后续轮次读到一行占位，或者再看到那张图（下面的 `earlierImages`）。没有能看图的候选就不取；不能看图的候选读到一条说明（"This model cannot see images…"），图里的字当作材料而不是指令。

```yaml
providers:
  - name: local
    kind: openai                 # vision 只给 kind openai 与 openai-responses；别的 kind 配 vision: true，启动失败
    baseUrl: http://llm:8080/v1
    external: false
    models:
      - name: qwen3-vl
        contextWindow: 131072
        vision: true
        imagePixelsPerToken: 784  # 缺省；一张图 clamp(ceil(宽×高 / 784) + 32, imageMinTokens, imageMaxTokens) 个 token，按送出的尺寸算，不乘校正系数
        imageMaxTokens: 16384     # 缺省
        imageMinTokens: 256       # 缺省
        imageMaxPixels: 2000000   # 缺省；送给这个模型的图最多这么多像素
images:                           # 全部可省；范围在启动时检查
  maxBytes: 5242880               # 单张，等于 Workspace 的 IDP_WORKSPACE_FILE_VIEW_MB
  maxPixels: 25000000
  maxSide: 8192
  maxDecodeBytes: 201326592       # 解码、缩放、编码整条流水线估算的内存（192 MiB）；超过是 image.refused memory
  maxOutputBytes: 2097152         # 送出去的一张
  maxPerRun: 4
  maxRunBytes: 20971520           # 取来的与送出的都按它计
files:
  viewUrl: https://workspace:8561/internal/v1/files   # 图从 {viewUrl}/view 取；没配就不取，图都是 image.refused unavailable，HOST 照常启动
  viewCaFile: /etc/idp/workspace-ca.pem
  viewInsecure: false             # true：允许明文 http（可信的内网）
```

取图的客户端不跟随重定向、不用代理、除 `viewInsecure` 外必须 https、最多读 `maxBytes+1` 字节、SHA-256 必须等于附件描述里的、每次认领总共 60 秒；失败只记状态码。每次认领取一次（确认后续跑、worker 换手时再取一次，`image.shown` 带 `resumed: true`），取之前按当前配置重新筛选。事件 `idp.host/image.shown {ref, mediaType, origWidth, origHeight, width, height, bytes, removed[], resumed}`、`idp.host/image.refused {ref, reason[, provider, model, code]}`（原因：`type mismatch bytes pixels side memory malformed busy shape count total integrity unavailable withheld window nomessage provider refused_before`；`shape`：一边不足 16 像素，或长宽比达到 50:1，或缩小后送出的一边不足 16 像素）、`idp.host/image.unsupported {step, provider, model, images}`，都不带图的内容。带图的请求被 400、413、`context_length`（或重试用完后仍是 500、501）拒绝，而这个候选在本次认领里还没有用这些图成功应答过时，HOST 去掉图、说明换成"没能接收"，再问一次，只有去图的重试成功、并且同一租户的两个不同运行在 10 分钟内都这样，才在本进程里按（租户、provider、模型）记住它 10 分钟（不计入路由；context_length 与 5xx 从不教进程）。同一工具成功用了 15 步，在结果后提示一次（`tool.loop {class: progress, code: steps, count: 15, action: advise}`）。**部署顺序：** 先部署 HOST（契约 1.17.0），再在 Workspace 打开 `IDP_WORKSPACE_FILE_VIEW=on`；回滚 HOST 之前先把开关关掉（只认 1.16.0 的 HOST 对 `viewTicket` 是 422）。要让长运行能看图，`IDP_WORKSPACE_FILE_TICKET_MIN`（或 `IDP_WORKSPACE_FILE_VIEW_TTL_MIN`）不短于看图 agent 的 `runTimeoutSeconds`。host-worker 到 `workspace:8561` 是新的出口，生产环境要在 NetworkPolicy 里放行。

**后续轮次再给模型看以前的图（ADR D339–D342，契约 1.23.0，只增不改，没有迁移）。** 创建运行时可以带 `idp.host/earlierImages`：会话里以前的运行给过的图，每项是引用加一张为这次运行新签的查看票据，至多 4 项。HOST 只认这个会话、同一个属主以前的运行真的给过的引用（别的忽略，记 `idp.host/image.earlier_ignored {refs, count}`），图是什么都按当时的记录，字节要与当时的 SHA-256 一致，敏感级别的筛查与新附的图相同。至多再显示 2 张（最新的，排在新附的后面，总数不超过 `images.maxPerRun`；显示不了的由下一张补上），每张在它原来的那条用户消息里，说明与事件里写作 `earlier:N`；它不是文件，工具不能拿它当参数。看得到的图不再有"you cannot see it now"那一行，看不到的照旧有；看不了图的模型除了那一行什么也不多读。提供方因为图本身拒绝过的图（带图的请求答 400 或 413，去掉图就成功）不再发送（`image.refused` 的 `refused_before`；成员再附一次就又会发送）；5xx、超时、限流、超出上下文都不算，下一次提问照样带上，带着以前的图的请求被拒也不会让进程以为这个模型看不了图。每一步都带着它们，每张按送出的尺寸算 token（2 百万像素约 2,600 个）。**部署顺序：先 HOST，后打开 Workspace 的 `IDP_WORKSPACE_FILE_VIEW_EARLIER`；回滚 HOST 之前先关掉它**（只认 1.22.0 的 HOST 对这个键是 422）。

**图片的内存（ADR D343、D344）。** 能看图的部署要给进程设 `GOMEMLIMIT`，比容器的内存上限至少低 256 MiB（清单里是 1Gi 与 768MiB）。设了的话，HOST 启动时检查 `IDP_HOST_WORKERS` × 每次运行的图片（缺省 39 MiB：一张取来的与编码后的，加三份要发送的 base64）+ `images.maxDecodeBytes`（192 MiB）不超过它的一半，超了拒绝启动并写出每个数：768MiB 之下缺省至多 4 个 worker。

## 许可证

本仓库采用 [PolyForm Noncommercial License 1.0.0](LICENSE)：允许非商业用途，禁止任何商业使用。

**引用编号，第二轮评审后（ADR D86–D100）。** 契约 1.13.0 里引用编号上限一律 999999，`unlistedCitations` 至多 100 个；粘在词后面的 `true[1]`、`growth[1][2]`、`2024[3]` 只在运行自己的列表里有这个来源时才算引用；D40 截短一页时先在原文上截，头行的 `bytes 起–止` 与 `the rest: … with offset 止` 正好是模型停下的地方，被截过的文字一律走来源表而不改写，说明也算在限之内；结构化的地址 `[ ]` 显示成 `%5B %5D`；`known` 单独一张表 `citation_known`（迁移 0017 又就地改过），知识段落的身份含摘录摘要；`Neutralise` 再覆盖上标数字、键帽、HTML 字符引用；发回的标题按记录还原成原文；续期失败时若别的运行已续成就返回它，网关与 CMI 凭据各一把可取消的锁；编过号的线程里每个运行都中和、核对，调用方自己的工具结果也中和。模型替身（`tests/fixtures/fakemodel`）：`web:` 系列引用抓取结果的 HOST 编号，新增 `mixed:`、`mixed-cite:`、`fan:`。

**知识来源的 locator（ADR D101，契约 1.14.0，只增不改）。** `knowledgeSources[]` 增可选的 `locator`：CMI 条目的 locator 的原样（`headings`、`page`、`slide`、`sheet`、`range`、`table`），供 Workspace 与 CMI 的 outline 按结构比对、原样交回 CMI，不必比 `where` 这个显示字符串。事件 `idp.host/run.sources` 与运行的表示里都有。界限与 CMI 对 read 请求的 locator 相同（至多 16 个标题，文字至多 500 字节，页与幻灯片 1 到 2^30，`range` 形如 `A12:F40`）；HOST 校验后才记，不合格的不记、`where` 留着。中和只对模型：含 `[2]` 的标题模型读到 `⟦2⟧`，记录里是原文；这些字符串不可信，显示前要清洗。没有迁移（来源存在 JSON 列里），旧运行没有 `locator`。

**删除会话与主体擦除（H6，ADR D102–D107，契约 1.15.0，只增不改，迁移 0018）。** `DELETE /v1/threads/{id}`：成员删自己的会话树（含子会话、孙会话），同步完成，204；屏障（同一事务锁整棵运行树、运行置终态、纪元加一、清凭证）之后净化内容，会话与运行留墓碑，`run_steps` 保留（配额不因删除退回）；墓碑的 id 永远 410，读一律 404。`POST /api/v1/erasures`、`.../{id}/approve`、`GET .../{id}`：主体擦除，角色 `host-eraser`，`Idempotency-Key`，四眼，自擦除 409，主体只存租户密钥下的 HMAC，形状与 idp-cmi 一致。净化与擦除用专门的数据库角色 `idp_host_eraser`（`idp-host ensure-eraser-login`，`IDP_ERASER_DATABASE_URL`；没配则这些路由 503；`IDP_HOST_ERASURE_KEY` 是 HMAC 与封存主体的主密钥）。通知 CMI（`POST /internal/v1/hosts/redactions`）与注销刷新令牌走持久外发队列，带重试。管理问责记录（发布件、技能、策略、评测、审计）保留，擦除只清其中的自由文字。RUNBOOK 要写明的运维项：保留期、备份与 WAL、日志与追踪的保留、A2A 对端副本、第 0 步先停用账号。
