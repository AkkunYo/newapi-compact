# 星驰公益站 · New API 渠道插件

使用已有的星驰 API Key，在 New API 通过原生 Responses 接口使用星驰模型。v0.2.0 默认在预计第 95 轮自动摘录旧历史，用户可以在原对话里继续。摘录在网关本地生成，无需配置摘要服务或支付额外的模型调用费用。

## 安装

从 [GitHub Releases](https://github.com/AkkunYo/xingchi4newapi/releases/latest) 下载 `plugin.js`。在同一目录下载 `SHA256SUMS` 后可运行 `shasum -a 256 -c SHA256SUMS` 核对文件。

1. 在星驰面板确认 API Key 已绑定可用分组。可访问模型和客户端种类由星驰分组决定。
2. 在 New API 的插件管理页上传本目录的 `plugin.js`，启用 **星驰 Xingchi**（`akkunyo-xingchi`）。如宿主的渠道插件总开关关闭，先开启。已验证的宿主为官方 **v1.0.0-rc.52**。
3. 创建类型为 **插件渠道（61）** 的渠道，选择此插件，保留默认地址 `https://api.xingchiapi.com/v1`，在渠道 Key 字段填写星驰 API Key。获取并启用账号实际可用的模型，然后按 New API 的规则设置分组和价格。
4. 在该渠道的「请求头覆盖」填入下方 JSON，让星驰读取客户端自己的 User-Agent。星驰会拒绝不受支持的客户端。New API 后台模型测试缺少真实客户端的 UA，最终可用性请用实际编程客户端核对。
5. 在 New API 的「请求插件」设置里，使用同一份 **星驰 Xingchi** 创建并启用一个实例。「启动长对话处理的轮数」默认 95，可填 2–100，「自动压缩较早的对话历史」默认开启。保留实例的全局开关关闭、分组为空，将该实例绑定到星驰渠道并保存。已有 v0.1.0 实例可沿用原绑定和阈值。升级后如需继续手动处理，可在实例设置中关闭自动压缩。

```json
{"User-Agent": "{client_header:User-Agent}"}
```

客户端协议选择 OpenAI Responses，Base URL 填 `https://你的-New-API-域名/v1`。使用星驰分组支持的客户端和模型。建议发送完整历史和 `store: false`，并直接把系统指令放在 `instructions`。插件转发原生 `POST /v1/responses`、`POST /v1/responses/compact`，以及渠道的 `GET /v1/models`。JSON、SSE、工具调用和 token 用量沿用宿主的原生处理。

## 轮数和压缩

每个请求单独计算，取两个数字中的较大者：当前窗口的 user 消息条数，以及历史 assistant 消息和工具调用条数加上即将生成的一次回复。独立的 reasoning 项计入回复，紧接着有助手消息或工具调用时合并计数。工具结果不重复计数。遇到原生 compaction 输出标记后，从标记后的历史重新计数。相同请求重试、同一个 Key 并发多个会话都不会额外累计。

达到阈值时，插件只修改本轮发往星驰的 `input`。客户端保留完整对话，不需要执行 `/compact`。每次重放完整历史都会从该请求重新计算，插件不存储会话。普通请求和流式请求都只产生一次正常的上游调用。

插件在当前窗口保留首条和最新用户消息，以及最近最多 24 个输入条目。更早的纯文本按原角色去重和抽样，长文本截取首尾，摘录中的序号对应原条目位置。已完成且配对的旧文本工具调用可浓缩为工具名称，旧参数与结果细节会被省略。系统和开发者消息、图片、原生压缩记录、被引用的条目以及未配对的工具调用保留原格式。星驰看到的是有损摘录，精确引用久远日志或代码时，可在当前消息里重新附上原文。

如果保留这些条目后仍达到阈值，或管理员关闭自动压缩，插件沿用手动提醒，返回 HTTP 400 并提示 `/compact` 或 `/new`。阈值按历史轮数估算；少量超长消息仍可能达到模型自己的 token 上限。

专用 `/v1/responses/compact` 和可识别的 Codex 压缩请求会放行。远端压缩是否成功由星驰分组决定；若分组不支持它，请使用客户端本地压缩功能或新建对话。不同客户端的压缩命令和检查点提示可能不同。

带有 `previous_response_id` 或 `conversation` 时，插件只能看到本次提交的部分，会放行并跳过轮数判断。其他仅发送增量历史的请求也无法还原整段对话的轮数。部分星驰分组不支持 `previous_response_id`。若实际轮数上限低于 100，可降低实例阈值。已验证的入口是 HTTP(S) Responses，token 用量沿用上游响应。

## 验证

```sh
new-api plugin lint plugin.js
bash test/host.sh /path/to/new-api-v1.0.0-rc.52
```

第二条命令需要对应版本的宿主源码、Go 工具链和 jq。测试通过 Go overlay 将用例载入宿主，使用模拟上游响应和测试 Key 检查普通及流式请求、用量、模型列表、压缩路由和阈值。未使用真实账号测试。

协议和计数行为参考 [Magpie 星驰渠道](https://github.com/YuNINIya/magpie-xingchi) 和 [Magpie 95 轮提醒](https://github.com/linxiazhixi/magpie-save-xingchi-api-95)。
