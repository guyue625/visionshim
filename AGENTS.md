# AGENTS.md

Go 1.26+ 反向代理，让纯文本模型（DeepSeek、GLM）也能回答关于图片的问题。它拦截
OpenAI / Claude 格式的请求，把其中的图片交给视觉模型解析，用得到的文字原地替换
图片部件，再把纯文本请求转发给上游。

## 仓库

- GitHub: <https://github.com/guyue625/visionshim>

## 设计文档

动手改之前先读：

- `docs/superpowers/specs/2026-08-27-visionshim-design.md` — 已批准的设计，包含
  每个决策背后的理由。不要在不加说明的情况下偏离它。

## 命令

```bash
gofmt -w .                              # 格式化（改完 Go 代码必须执行）
go build -o visionshim .                # 构建
go run . --config config.yaml           # 启动开发服务
go test ./...                           # 运行全部测试
go test -v -run TestName ./internal/pkg # 运行单个测试
go vet ./...                            # 静态检查（提交前必须执行）
```

## 配置

- 默认配置路径：`config.yaml`（模板：`config.yaml.example`）
- `config.yaml` 已被 gitignore；它保存本地端点和凭据
- `${VAR}` 形式的值从环境变量展开；永远不要提交凭据

## 架构

依赖方向是单向的：`proxy` → `shim` → `adapter` / `vision` / `cache`，它们都依赖
`config`。保持这个方向。

- `internal/config/` — 配置加载、校验、纯文本模型匹配
- `internal/adapter/` — 按格式定位媒体部件并原地替换。它认识 JSON 形状，
  但不得发起网络调用。
- `internal/vision/` — 把媒体字节变成文字。不得认识 JSON 形状。
- `internal/cache/` — 以「内容哈希 + 模型 + 提示词」为键的描述缓存
- `internal/shim/` — 只做编排；不得触碰 HTTP
- `internal/proxy/` — HTTP 服务、鉴权、上游转发、有界的 body 缓冲；不得解析媒体。
  改写后必须重算 `Content-Length`；每次写入都要 flush，否则 SSE 会被缓冲住。

`adapter` 和 `vision` 必须互不知晓。`shim` 是唯一同时认识两者的地方。

## 不变量

这些是承重的保证。破坏其中任何一条都是 bug，哪怕测试全绿。

- **无损转发。** 除图片部件外，任何内容都必须原封不动地到达上游。不需要改写时，
  转发你手里那份原始字节 —— 绝不是重新序列化的副本。不含图片的请求必须逐字节透传。
- **永远不要成为失败的原因。** 任何内部错误都降级为透明转发或占位文字，绝不返回
  5xx。本服务唯一允许直接拒绝的请求，是客户端鉴权失败的请求。这条约束的是请求
  路径；启动时的校验仍然可以拒绝启动。
- **上游转发不设超时。** 响应可能流式输出好几分钟。服务器只设 `ReadHeaderTimeout`，
  绝不设 `WriteTimeout`。视觉阶段是唯一的例外，它自带有界预算。
- **视觉预算由整个阶段共享，不是 per-call。** `vision.timeout` 通过单个 context
  约束整个阶段。per-call 超时会让延迟跨批次累加，结果是 shim 自己先耗尽了客户端的
  超时，而一个字节都还没发出去。
- **鉴权覆盖每一条路由**，包括透传路径。
- **失败的描述永不入缓存。** 被跳过的也一样。
- **`max_images` 限制的是视觉调用次数，不是图片数量。** 缓存命中是免费的，不得
  消耗预算。未命中缓存的集合超过上限时，保留文档顺序中的最后 N 个 —— 越靠后越
  接近用户此刻在问的东西。
- **`api_keys` 为空且 `listen` 不是回环地址时，拒绝启动。** 默认监听地址是
  `0.0.0.0`；静默启动会把上游账号池暴露给整个局域网。

## 代码约定

- 改动保持小而简单（KISS）
- 代码注释一律用英文
- 遵循 `gofmt`；import 分组按 goimports 风格
- 错误要包裹上下文：`fmt.Errorf("describe image: %w", err)`
- `main.go` 之外不得使用 `log.Fatal` / `log.Fatalf`；改为返回 error
- 被遮蔽的变量加方法名后缀：`errStart := server.Start()`
- defer 中的错误要处理：`defer func() { if err := f.Close(); err != nil { ... } }()`
- 绝不在 info 级别记录凭据、完整 base64 图片载荷或请求体
- 测试不得依赖真实网络；使用 `httptest` 和假的 `Describer`
