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

已实现。见 [设计文档](docs/superpowers/specs/2026-08-27-visionshim-design.md)。

## 快速开始

```bash
cp config.yaml.example config.yaml
# 编辑 config.yaml：upstream.base_url 指向你的后端，配好 api_keys
export VISIONSHIM_API_KEY=your-client-key
export UPSTREAM_API_KEY=your-upstream-key

go build -o visionshim .
./visionshim --config config.yaml
```

把客户端的 base URL 指向 `http://<host>:8318` 即可。

**注意**：`api_keys` 留空时服务只允许绑定回环地址。默认 `listen` 是
`0.0.0.0:8318`，无凭据配置会直接拒绝启动 —— 否则局域网内任何设备都能
通过它使用你的上游账号。

## 支持范围

- 请求格式：OpenAI（`/v1/chat/completions`）、Claude（`/v1/messages`）
- 媒体类型：图片（PDF、音频预留扩展位）
