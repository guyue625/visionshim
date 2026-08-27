# visionshim 设计文档

日期：2026-08-27
状态：已确认，待实现

## 背景

单模态模型（DeepSeek、GLM 等）无法接收图片。给它们发带图请求时，上游 API 直接返回 400。

期望的行为是：请求在到达这些模型之前，先由一个支持视觉的模型把图片解析成文字，再把纯文本请求交给原模型。原模型不需要知道图片曾经存在。

## 目标

- 任何能配置 base URL 的客户端（NextChat、LobeChat、Cherry Studio、Cursor 等）零改造接入
- 除图片以外的请求内容原样转发，不因中转丢失任何字段
- 单模态模型能回答关于图片的问题

## 非目标

- 不做模型路由、负载均衡、账号池（CLIProxyAPI 已经做了）
- 不改写响应（响应侧是纯文本，无需处理）
- 首版不处理 PDF、音频（架构留扩展位，见「扩展路径」）

## 为什么不用 MCP

MCP 是模型主动调用工具的协议：模型看到请求，决定调用工具，拿到结果继续推理。

这里的问题是模型从一开始就收不到图片——图片必须在到达模型之前消失，否则上游 API 直接报 400。模型无法「决定」去解析一个它根本看不见的东西。

硬凑的方案是客户端先把图片上传到某处拿 URL，再把 URL 当文本塞进 prompt，然后模型调 MCP 工具去读那个 URL。这要求每个客户端改造上传逻辑，且多一次往返。

本质上这是请求预处理，不是工具调用，必须在请求路径上做。

## 为什么是独立服务

CLIProxyAPI 有 `InterceptRequestBeforeAuth` 插件钩子，能在进程内完成同样的改写。但插件只有 CLIProxyAPI 装得上——NextChat 这类前端应用没有可以装插件的位置，它们能配置的只有 base URL。

所以通用性来自 HTTP，不来自插件机制。

```
NextChat ──┐
LobeChat ──┼──→ visionshim :8318 ──→ CLIProxyAPI :8317 ──→ DeepSeek / GLM
Cherry   ──┘         │                      ↑
                     └── 视觉解析 ──────────┘
                         （复用现有账号池）
```

视觉解析请求也打回 CLIProxyAPI，因此不需要额外配置 API key。

核心逻辑抽成不依赖 CLIProxyAPI 的纯 Go 包，以后需要进程内部署时可以再套一层插件外壳复用，不必重写。

## 关键决策

| 决策 | 选择 | 理由 |
|---|---|---|
| 媒体范围 | 首版只做图片 | 图片是客户端最常见用法，视觉模型能力最成熟。架构留扩展位 |
| 请求格式 | OpenAI + Claude | 覆盖绝大多数客户端 |
| 描述位置 | 原地替换 | 保持指代关系。「看这张图和下面那段代码」不会错位 |
| 解析失败 | 占位文字 + 继续 | 模型会诚实说看不到图，而不是假装看得见 |
| 访问控制 | shim 自己校验 key | 需监听 0.0.0.0 供局域网设备访问，必须有独立鉴权 |
| 内部结构 | 按格式做适配器 | 保证无损转发（见下） |

### 为什么不归一化成内部模型

把两种格式解析成统一内部结构再序列化回去，概念上更干净，但归一化往返是有损的：只要建模时漏了某个字段（`logprobs`、`tool_choice` 变体、客户端自定义扩展、上游新增参数），它就在往返中消失。等于要把 OpenAI 和 Claude 的完整请求 schema 全部建模并持续跟进两家更新。

适配器方案只做局部修改，不认识的字段天然原样保留，因为从未解析它们。

### 为什么不用通用 JSON 树遍历

递归扫描整个 JSON 按结构特征猜哪个节点是图片，代码量最小，但会误伤：某个业务字段恰好长得像图片部件就被改写了。且替换的容器结构仍需分格式处理，省不掉多少代码。

## 架构

```
visionshim/
  main.go                    启动、装配、优雅退出
  internal/
    config/                  配置加载 + 校验 + 模型匹配
      config.go
      match.go               纯文本模型清单匹配（支持 prefix*）
    adapter/                 格式适配器
      adapter.go             Adapter 接口 + MediaRef 定义
      openai.go              OpenAI 格式定位与替换
      claude.go              Claude 格式定位与替换
      registry.go            按路由选适配器
    vision/                  图片 → 文字
      describer.go           Describer 接口与实现
      client.go              HTTP 调用与响应解析
    cache/
      lru.go                 按内容 hash 缓存描述
    shim/
      shim.go                编排：检测 → 解析 → 改写
    proxy/
      server.go              路由、鉴权、监听
      forward.go             转发上游（含 SSE 哑管道）
```

依赖方向单向：`proxy` → `shim` → `adapter` / `vision` / `cache`，均依赖 `config`。

`adapter` 与 `vision` 互不相识——适配器只在 JSON 里找和换，视觉调用只把图片字节变成文字，由 `shim` 撮合。两者可独立测试。

| 包 | 职责 | 明确不做 |
|---|---|---|
| `adapter` | 定位图片部件、原地替换文本 | 不发网络请求，不知道视觉模型存在 |
| `vision` | 收图片字节返回描述文字 | 不知道 JSON 结构 |
| `cache` | 按 hash 存取描述 | 不知道图片来源 |
| `shim` | 串起上述三者 | 不碰 HTTP |
| `proxy` | HTTP 收发、鉴权、转发 | 不懂图片 |

## 核心接口

```go
// MediaKind 分类媒体类型。首版只有 KindImage，PDF / 音频从这里扩展。
type MediaKind string

const KindImage MediaKind = "image"

// MediaRef 指向请求体中的一个媒体部件。
type MediaRef struct {
    Kind     MediaKind
    MIMEType string
    Data     []byte // base64 解码后的原始字节
    URL      string // 远程 URL 形态时使用
    // container 指向原 JSON 节点，替换时原地改写
    container map[string]any
}

// Adapter 定位并替换特定请求格式中的媒体部件。
type Adapter interface {
    Format() string
    LocateMedia(body map[string]any) ([]MediaRef, error)
    ReplaceMedia(ref MediaRef, text string) error
}

// Describer 把媒体转成文字描述。
type Describer interface {
    Describe(ctx context.Context, media MediaRef) (string, error)
}
```

两种格式的图片部件形状：

```
OpenAI: {"type":"image_url", "image_url":{"url":"data:image/png;base64,..."}}
Claude: {"type":"image", "source":{"type":"base64","media_type":"image/png","data":"..."}}
```

文本部件形状两家一致，都是 `{"type":"text","text":"..."}`，所以替换产物通用。差异只在图片部件识别，以及 Claude 的 `system` 是顶层字段而 OpenAI 的 system 在 `messages` 数组内——定位逻辑必须分开。

`image_url.url` 支持 `data:` 内联和 `http(s):` 远程两种形态，都要处理。

## 数据流

```
POST /v1/chat/completions（或 /v1/messages）
 │
 ├─ 1. 校验客户端 key ────────────── 不通过 → 401，不转发
 │
 ├─ 2. 读取 body，只解析 model 字段
 │      └─ 不在纯文本清单 → 原始字节原样转发 ✓
 │
 ├─ 3. 完整解析成 map[string]any
 │      └─ 解析失败 → 原始字节原样转发 ✓
 │
 ├─ 4. adapter.LocateMedia()
 │      └─ 没找到图片 → 原始字节原样转发 ✓
 │
 ├─ 5. 每张图算 SHA-256
 │      ├─ 缓存命中 → 直接用
 │      └─ 未命中 → 进队列
 │
 ├─ 6. 并发调视觉模型（上限 concurrency）
 │
 ├─ 7. adapter.ReplaceMedia() 原地替换
 │
 ├─ 8. 重新序列化
 │      └─ 序列化失败 → 原始字节原样转发 ✓
 │
 └─ 9. 转发上游，响应流原样回吐
```

四个 ✓ 分支转发的是**原始字节**，不是重新序列化的结果。不需要改动时连一次 JSON 往返都不做，从物理上保证零污染。这是无损转发的落地方式。

第 2 步只解析 `model` 一个字段就能短路掉大部分请求（日常对话多数不带图），开销可忽略。

**并发与去重**：请求内按 hash 去重，同一张图在 history 里出现三次只解析一次；跨请求靠缓存。两层叠加后，十轮对话带同一张图实际只调用视觉模型一次。这是决定可用性的关键——不做的话每轮都会重复解析全部历史图片。

远程 URL 图片的 hash 用 URL 字符串本身，不下载图片内容。

**缓存 key 不只是图片 hash**，还要拼上视觉模型名和 prompt 的指纹：`sha256(图片) + model + sha256(prompt)`。否则改了 prompt 或换了视觉模型之后，旧的描述会继续被命中，调优时会以为配置没生效。

**`max_images` 按整个请求计数**（不是按单条消息），超限判定按文档顺序：前 N 张正常解析，其余直接用占位文字。去重发生在计数之前，所以重复出现的同一张图只占一个名额。

## 错误处理

核心原则：**shim 永远不能成为请求失败的原因**。最坏情况退化成透明转发。

| 失败点 | 行为 |
|---|---|
| 客户端 key 不对 | 401，不转发 |
| body 不是合法 JSON | 原样转发 |
| `model` 字段缺失或非字符串 | 原样转发 |
| 模型不在纯文本清单 | 原样转发 |
| 没找到图片 | 原样转发 |
| 视觉调用失败（网络 / 5xx / 超时） | 占位文字，继续 |
| 视觉返回空描述 | 占位文字，继续 |
| 图片数超过 `max_images` | 超出部分用占位文字 |
| base64 解码失败 | 该图用占位文字，其余正常 |
| 重新序列化失败 | 原样转发原始字节 |
| 上游失败 | 状态码和 body 原样透传 |

占位文字带上原因，例如 `[图片解析失败: vision model timeout]`。这样模型会诚实说明看不到图片，而不是假装看得见，同时能立刻定位是哪一环出问题。

**失败的描述不进缓存**，否则一次网络抖动会让这张图在后续所有轮次里永久显示解析失败。

## 超时策略

分清三处，搞错会导致流式响应被掐断：

- **服务端只设 `ReadHeaderTimeout`**，防慢速攻击。不设 `WriteTimeout`，否则长回答被中途切断
- **视觉调用有超时**（默认 60s，可配）。这是有界子请求，卡住会拖死整个用户请求
- **上游转发不设超时**。回答可能生成数分钟，任何超时都是错的

## 配置

```yaml
# 监听地址。需要局域网设备（手机上的 NextChat 等）访问时用 0.0.0.0。
# 默认 :8318，避免与 CLIProxyAPI 的 8317 冲突。
listen: "0.0.0.0:8318"

# 客户端凭据。客户端必须携带其中之一，否则 401。
# 留空表示不校验——仅在 listen 绑定 127.0.0.1 时可接受。
api_keys:
  - "${VISIONSHIM_API_KEY}"

upstream:
  # 后端根地址，不含 /v1。指向 CLIProxyAPI。
  base_url: "http://127.0.0.1:8317"
  # 访问后端的凭据。留空则原样转发客户端凭据。
  api_key: "${UPSTREAM_API_KEY}"

vision:
  model: "gemini-3.5-flash"
  prompt: |
    详细描述这张图片的内容。如果包含文字、表格、代码或报错信息，
    请完整转录，不要概括。
  # 留空则复用 upstream 的地址与凭据
  base_url: ""
  api_key: ""
  timeout: "60s"
  max_images: 8
  concurrency: 4

# 纯文本模型清单。支持结尾 * 前缀匹配，大小写不敏感。
text_only_models:
  - "deepseek-chat"
  - "deepseek-reasoner"
  - "glm-4-*"

cache:
  max_entries: 1000

log_level: "info"
```

`${VAR}` 形式的值从环境变量展开，凭据不写进配置文件。

`upstream.base_url` 会自动剥掉结尾的 `/v1` 和多余斜杠——客户端配置里习惯带 `/v1`，直接复制过来是常见错误。

视觉 prompt 放在配置里而非硬编码，因为**描述质量直接决定这个功能的上限**：单模态模型只能看到这段文字，描述里漏掉的信息就是永久丢失。默认 prompt 要求完整转录文字和代码，因为实际场景中截图带代码或报错的比例很高，这类内容被概括成「一张代码截图」就失去意义了。

## 路由

| 路由 | 处理 |
|---|---|
| `POST /v1/chat/completions` | OpenAI 适配器 |
| `POST /v1/messages` | Claude 适配器 |
| 其他所有路径 | 纯透传（`/v1/models` 等） |

适配器**按路由路径选择，不按模型名猜**。客户端用哪个端点就意味着它在说哪种格式。

鉴权对所有路由生效，包括纯透传的路径——否则 `/v1/models` 会变成未授权的信息泄露点。

## 测试

按包分层，均不需要真实网络。

- **`adapter`** —— 表驱动，两种格式的真实请求体。最重要的守门测试：**不含图片的请求必须字节级完全一致地穿过**。这是无损转发保证的验证点
- **`config`** —— 前缀匹配、默认值、`/v1` 剥离、校验失败场景
- **`cache`** —— LRU 淘汰、命中 / 未命中
- **`vision`** —— `httptest` 假服务器，重点覆盖超时、5xx、空响应等失败路径
- **`shim`** —— 注入假 `Describer` 返回固定字符串，验证编排、请求内去重、`max_images` 上限
- **`proxy`** —— `httptest` 端到端配假上游，验证鉴权、透传、SSE 流式不被缓冲

## 扩展路径

### 加 PDF / 音频

1. `MediaKind` 增加 `KindPDF` / `KindAudio`
2. 各 `Adapter` 的 `LocateMedia` 认识对应部件类型
3. 新增 `Describer` 实现，`shim` 按 `MediaKind` 查表分派

流程本身不变。PDF 需要额外考虑长度策略——文档转出的文字容易撑爆单模态模型的上下文，这是首版不做的主要原因。

### 加 Gemini 格式

新增 `adapter/gemini.go` 实现 `Adapter`，在 `registry.go` 注册路由。识别 `parts[].inlineData` / `parts[].fileData`。

### 做成 CLIProxyAPI 插件

`internal/` 下除 `proxy` 外的包都不依赖 HTTP 和 CLIProxyAPI，可直接复用：新建插件外壳实现 `InterceptRequestBeforeAuth`，把 body 交给 `shim` 处理后返回。省掉一次本地网络跳转。
