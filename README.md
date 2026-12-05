# 星驰公益站 · New API 渠道插件

使用已有的星驰 API Key，在 New API 通过原生 Responses 接口使用星驰模型。客户端继续使用自己的 New API 地址和令牌。默认在预计第 95 轮发出提示，留出压缩对话的空间。

## 安装

从 [GitHub Releases](https://github.com/AkkunYo/xingchi4newapi/releases/latest) 下载 `plugin.js`。在同一目录下载 `SHA256SUMS` 后可运行 `shasum -a 256 -c SHA256SUMS` 核对文件。

1. 在星驰面板确认 API Key 已绑定可用分组。可访问模型和客户端种类由星驰分组决定。
2. 在 New API 的插件管理页上传本目录的 `plugin.js`，启用 **星驰 Xingchi**（`akkunyo-xingchi`）。如宿主的渠道插件总开关关闭，先开启。已验证的宿主为官方 **v1.0.0-rc.52**。
3. 创建类型为 **插件渠道（61）** 的渠道，选择此插件，保留默认地址 `https://api.xingchiapi.com/v1`，在渠道 Key 字段填写星驰 API Key。获取并启用账号实际可用的模型，然后按 New API 的规则设置分组和价格。
4. 在该渠道的「请求头覆盖」填入下方 JSON，让星驰读取客户端自己的 User-Agent。星驰会拒绝不受支持的客户端。New API 后台模型测试缺少真实客户端的 UA，最终可用性请用实际编程客户端核对。
5. 在 New API 的「请求插件」设置里，使用同一份 **星驰 Xingchi** 创建并启用一个实例。「开始提示的轮数」默认 95，可填 2–100。保留实例的全局开关关闭、分组为空，在刚创建的星驰渠道中将该实例加入请求插件列表并保存。**轮数提醒从这一步开始生效。**

```json
{"User-Agent": "{client_header:User-Agent}"}
```

客户端协议选择 OpenAI Responses，Base URL 填 `https://你的-New-API-域名/v1`。使用星驰分组支持的客户端和模型。建议发送完整历史和 `store: false`，并直接把系统指令放在 `instructions`。插件转发原生 `POST /v1/responses`、`POST /v1/responses/compact`，以及渠道的 `GET /v1/models`。JSON、SSE、工具调用和 token 用量沿用宿主的原生处理。

## 轮数和压缩

每个请求单独计算，取两个数字中的较大者：当前窗口的 user 消息条数，以及历史 assistant 消息和工具调用条数加上即将生成的一次回复。独立的 reasoning 项计入回复，紧接着有助手消息或工具调用时合并计数。工具结果不重复计数。遇到原生 compaction 输出标记后，从标记后的历史重新计数。相同请求重试、同一个 Key 并发多个会话都不会额外累计。

在完整历史的普通请求达到阈值时，New API 在发送到星驰之前返回 HTTP 400。宿主的错误码为 `request_rejected`，消息中给出当前预计轮数、阈值、`context_length_exceeded` 及操作提示。用户可在客户端执行 `/compact`，或者开新对话（Codex 中为 `/new`）。请求被拦截时不会产生星驰 token 用量。压缩或新会话带来的短历史会重新计数。

专用 `/v1/responses/compact` 和可识别的 Codex 压缩请求会放行。远端压缩是否成功由星驰分组决定；若分组不支持它，请使用客户端本地压缩功能或新建对话。不同客户端的压缩命令和检查点提示可能不同。

带有 `previous_response_id` 或 `conversation` 时，插件只能看到本次提交的部分，会放行并跳过轮数判断。其他仅发送增量历史的请求也无法还原整段对话的轮数。部分星驰分组不支持 `previous_response_id`。若实际轮数上限低于 100，可将提醒提前至适合该分组的值。插件不改写 token 用量，不自动删减或归档对话。默认使用 HTTP；WebSocket 多轮增量历史同样受可见范围限制。

## 验证

```sh
new-api plugin lint plugin.js
bash test/host.sh /path/to/new-api-v1.0.0-rc.52
```

第二条命令需要对应版本的宿主源码、Go 工具链和 jq。测试通过 Go overlay 将用例载入宿主，使用模拟上游响应和测试 Key 检查普通及流式请求、用量、模型列表、压缩路由和阈值。未使用真实账号测试。

协议和计数行为参考 [Magpie 星驰渠道](https://github.com/YuNINIya/magpie-xingchi) 和 [Magpie 95 轮提醒](https://github.com/linxiazhixi/magpie-save-xingchi-api-95)。
