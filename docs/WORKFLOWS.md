# Morign 核心工作流

## 0. Event 驱动架构

```mermaid
graph LR
    LLM[LLM StreamChat] -->|yields| EV[llm.Event]
    EV --> |delta| CLIENT[Client SSE]
    EV --> |Runner.Persist| RS[Runner]
    RS --> |AppendEvent| HS[HistoryStore]
    RS --> |MergeDelta| SS[SessionStore]
    RS --> |CreateUsageRecord| DB[(PostgreSQL)]
```

- **Event**: 统一的事件结构体 (`llm.Event`)，包含 Delta、Think、ToolCalls、Usage、Actions 等
- **Runner.Persist**: 统一持久化入口，同时处理历史追加、状态合并、用量记录
- **HistoryStore / SessionStore**: 通过适配器模式对接 `stores.Storage`

## 1. Web Chat 完整流程

> 下述为旧同步路径（保留不变）。新的异步路径见 1A；两条路径共享同一个事件内核 `consumeTurn`，事件语义只有一份实现。

```mermaid
sequenceDiagram
    participant Client as 客户端
    participant MW as OAuth Middleware
    participant API as api.postChat
    participant Prep as prepareChatRequest
    participant AL as AgentLoop
    participant LLM as LLM Client
    participant TE as ToolExecutor
    participant TR as Tool Registry
    participant DB as Database

    Client->>MW: POST /api/chat
    MW->>MW: 从 Cookie/Header 提取 Token
    MW->>API: 注入 OAuth Context

    API->>Prep: prepareChatRequest(ctx, param)
    Prep->>Prep: prepareSystemMessage()
    Note over Prep: 稳定 system: SystemPrompt + ToolsPrompt + ChannelPrompt + 记忆引导 + 技能索引
    Note over Prep: 末位会话常量: 用户名（会话内不变，故不影响前面的共享前缀）
    Note over Prep: 逐轮数据（时间/记忆清单/知识库命中）不进 prompt，经工具按需获取

    Prep->>DB: ListHistory(sessionID)
    DB-->>Prep: 历史消息
    Prep->>Prep: 构建 messages[] (sys + history + 显式激活 + user)
    Prep-->>API: chatRequest{messages, tools, cs}

    alt 流式 (SSE)
        API->>API: iter.Seq2 yield loop
        loop 工具调用循环 (max 12 iterations)
            API->>LLM: StreamChat → iter.Seq2[*Event, error]
            LLM-->>API: Event{Delta, Think, ToolCalls, Done}
            API->>Client: SSE writeEvent(delta)
            alt Done 且有 ToolCalls
                API->>Client: SSE writeEvent(toolCalls, finishReason)
            end
            alt 有 ToolCalls
                API->>TE: ExecuteToolCalls(messages, toolCalls)
                loop 每个 ToolCall
                    TE->>TR: Invoke(name, params)
                    alt 内置工具
                        TR->>DB: kb_search / memory_*
                        DB-->>TR: results
                    else MCP 工具
                        TR->>TR: callServerTool (SSE/Streamable)
                    end
                    TR-->>TE: tool result
                    TE-->>API: Event{ToolResult}
                    API->>Client: SSE writeEvent(role=tool, toolResult)
                end
                TE-->>API: updated messages (含 tool results)
            else 无 ToolCalls
                API->>API: break loop
            end
        end
        API->>Runner: Runner.Persist(sessionID, event) for each Event
        API->>DB: AddHistory + Save
    else 非流式
        API->>AL: RunNonStreaming(messages, tools)
        loop 工具调用循环
            AL->>LLM: Chat(messages, tools)
            LLM-->>AL: {content, toolCalls, usage}
            alt 有 ToolCalls
                AL->>TE: ExecuteToolCalls(messages, toolCalls)
                TE-->>AL: updated messages (含 tool results)
            else 无 ToolCalls
                AL-->>API: final answer
            end
        end
        API->>Runner: Persist final event
        API->>Client: JSON {text}
    end
```

## 1A. Web Chat 异步轮次流程（提交与消费分离）

```mermaid
sequenceDiagram
    participant C as 客户端
    participant W as web/api
    participant Q as PG(convo_chat_turn + convo_turn_event)
    participant T as turns.Worker

    C->>W: POST /api/turns
    W->>W: prepareChatRequest + acquireChatTurn(async)
    W->>Q: CreateTurn(queued, 含 Request 快照)
    W-->>C: 202 {turnId, csid}

    C->>W: GET /api/turns/{tid}/events?after=0
    W->>T: 先订阅 hub
    W->>Q: 分页回放事件
    W-->>C: SSE id=1..n（先回放后实时，seq 去重）

    T->>Q: ClaimNextTurn（SKIP LOCKED，同会话互斥）
    T->>T: 按 OwnerID 重建身份(User+token) → 凭快照重跑 prepareChatRequest
    T->>T: consumeTurn（与旧路径同一内核）
    T->>Q: 事件批量落库（终态前强制 flush）
    T--)W: hub 实时广播
    W-->>C: SSE id=n+1..
    T->>Q: finishTurn（succeeded/failed/cancelled/interrupted）
    T--)W: hub 关闭
    W->>Q: 终态尾读补尾；缺 done 则合成
    W-->>C: done + [DONE]

    Note over C,W: 断线只退订；重进经 GET /api/conversation/{csid}/turns(?since=轮次id) 发现并续传
    C->>W: POST /api/turns/{tid}/cancel
    W->>Q: queued 条件更新 / 运行中经注册表取消
```

要点：
- 提交不开始执行；queued 的执行权翻转只属于 worker 的原子领取。
- 同会话严格串行、跨会话可并发；执行中不抢占新提问（排队 FIFO）；停止是显式指令。
- 事件日志是唯一事实源：直播走 hub、续传走日志回放，二者按 seq 去重；崩溃窗口丢的只是尾部事件（终答在原始记录，轮次标 interrupted）。
- worker 执行前按轮次归属重建请求者身份（工具集过滤、per-user MCP 头、记录归属）。

## 2. Platform Channel 消息流程

```mermaid
sequenceDiagram
    participant User as 平台用户 (微信/飞书)
    participant Platform as 平台服务器
    participant CH as Channel Handler
    participant Prep as prepareSystemMessage
    participant AL as AgentLoop
    participant LLM as LLM Client
    participant TE as ToolExecutor
    participant DB as Database

    User->>Platform: 发送消息
    Platform->>CH: Webhook Callback
    CH->>CH: MessageHandler(p, msg)

    CH->>DB: GetUserWith(userID)
    alt 用户存在
        DB-->>CH: User + OAuth Token
        CH->>CH: ctx = ContextWithUser + OAuthToken
    else 用户不存在
        CH->>CH: 继续（匿名上下文）
    end

    CH->>CH: DetectCommand(content)
    alt 匹配命令 (/reset 等)
        CH->>CH: 执行命令
        CH->>Platform: Reply("会话已重置")
    else 普通消息
        CH->>Prep: buildChatMessagesAndTools()
        Prep-->>CH: messages + tools

        alt 支持 Streaming (如企业微信 WebSocket)
            CH->>CH: handleStreamingReply()
            CH->>Platform: StartStream("正在思考...")
            loop 工具调用循环
                CH->>LLM: StreamChat(messages, tools)
                LLM-->>CH: stream chunks
                CH->>Platform: AppendStream(content)
                alt 有 ToolCalls
                    CH->>TE: ExecuteToolCalls()
                    TE-->>CH: updated messages
                else 无 ToolCalls
                    CH->>CH: break
                end
            end
            CH->>Platform: FinishStream(finalContent)
        else 普通回复
            CH->>CH: handleRegularReply()
            CH->>AL: RunNonStreaming()
            AL-->>CH: final answer
            CH->>Platform: Reply(answer)
        end

        CH->>DB: AddHistory + Save
    end
```

## 3. CLI Agent 流程

```mermaid
flowchart TD
    A[CLI: morign agent -m 'msg'] --> B[InitDB]
    B --> C[NewLLMClient]
    C --> D[LoadPreset]
    D --> E[NewRegistry<br/>注册内置工具]
    E --> F[LoadServers<br/>加载活跃的 MCP Server]
    F --> G[NewAgent]
    G --> H{BuildSystemMessage}
    H --> I["稳定 system prompt + tools<br/>无逐轮注入"]

    I --> J{交互模式?}
    J -->|是| K[REPL Loop]
    J -->|否| L[单次对话]

    K --> M[读取用户输入]
    M --> N{/exit?}
    N -->|是| Z[退出]
    N -->|否| O{Stream?}
    O -->|是| P[StreamChat + Tool Loop]
    O -->|否| Q[Chat + Tool Loop]

    L --> R{Stream?}
    R -->|是| P
    R -->|否| Q

    P --> S[输出结果]
    Q --> S
    S --> M
```

## 4. 工具调用执行流程

```mermaid
flowchart TD
    Start([LLM 返回 ToolCalls]) --> Check{len(toolCalls) > 0?}
    Check -->|否| Done([返回最终回答])
    Check -->|是| Append[追加 Assistant Message<br/>含 tool_calls + thinking]

    Append --> Loop[遍历每个 ToolCall]
    Loop --> Parse[解析 Arguments JSON]
    Parse --> Invoke[Registry.Invoke(name, params)]

    Invoke --> Match{工具类型?}
    Match -->|kb_search| KB[(知识库<br/>pgvector 相似度匹配)]
    Match -->|kb_create| KBCreate[(写入 Document)]
    Match -->|memory_*| Mem[(用户记忆 CRUD<br/>含向量化)]
    Match -->|fetch| Fetch[HTTP GET<br/>HTML→Markdown]
    Match -->|capability_*| Cap[(API 能力匹配<br/>+ HTTP 调用 Bus)]
    Match -->|MCP Server| MCP[远程 MCP 调用<br/>SSE / Streamable HTTP]

    KB --> Result[formatToolResult]
    KBCreate --> Result
    Mem --> Result
    Fetch --> Result
    Cap --> Result
    MCP --> Result

    Result --> AppendTR[追加 Tool Message<br/>role=tool, content=result]
    AppendTR --> Loop

    Loop --> |所有 ToolCall 处理完| BackToLLM[返回 updated messages]
    BackToLLM --> Start
```

## 5. MCP Server 连接生命周期

```mermaid
flowchart LR
    A[启动时<br/>LoadServers] --> B[查询 active MCP Servers]
    B --> C{TransType?}
    C -->|SSE| D[transport.NewSSE]
    C -->|Streamable| E[transport.NewStreamableHTTP]

    D --> F[client.NewClient]
    E --> F

    F --> G[client.Start]
    G --> H[client.Initialize<br/>MCP 协议握手]
    H --> I[client.ListTools]
    I --> J[注册工具到 Registry<br/>前缀: serverName-toolName]

    J --> K{运行时}
    K --> |Tool Call| L[callServerTool]
    L --> M[server.client.CallTool]
    M --> N[convertMCPToolResult]
    N --> K

    K --> |RemoveServer| O[删除 invokers]
    O --> P[过滤 tools 列表]
    P --> Q[client.Close]
```

## 6. 知识库文档导入与向量化流程

```mermaid
flowchart TD
    A[CLI: morign import docs.csv] --> B[读取 CSV 文件]
    B --> C[逐行解析]
    C --> D{Document 存在?}
    D -->|否| E[CreateDocument]
    D -->|是| F[UpdateDocument]
    E --> G[生成 Subject<br/>title + heading + content]
    F --> G
    G --> H[GetEmbedding<br/>调用 LLM Embedding API]
    H --> I[CreateOrUpdate DocVector<br/>存入 corpus_vector_400]
    I --> J[记录 diff log]
    J --> C
    C --> |EOF| K([完成])

    L[CLI: morign embedding -t doc] --> M[查询未向量化文档]
    M --> N[批量 GetEmbedding]
    N --> O[批量 Upsert DocVector]
    O --> P([完成])
```
