# visionshim

让单模态模型（DeepSeek、GLM 等）能回答关于图片的问题。

它是一个反向代理：拦截带图片的请求，先让支持视觉的模型把图片解析成文字，
把图片部件原地替换成描述，再把纯文本请求转发给原模型。原模型不需要知道
图片曾经存在。

任何能配置 base URL 的客户端都能零改造接入 —— NextChat、LobeChat、
Cherry Studio、Cursor 等。

```
NextChat ──┐
LobeChat ──┼──→ visionshim :8318 ──→ CLIProxyAPI :8317 ──→ DeepSeek / GLM
Cherry   ──┘         │                      ↑
                     └── 视觉解析 ──────────┘
```

## 状态

设计已确认，实现中。见 [设计文档](docs/superpowers/specs/2026-08-27-visionshim-design.md)。

## 支持范围

- 请求格式：OpenAI（`/v1/chat/completions`）、Claude（`/v1/messages`）
- 媒体类型：图片（PDF、音频预留扩展位）
