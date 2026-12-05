const api = "https://api.xingchiapi.com/v1";
const responses = "/v1/responses";
const checkpoint = "You are performing a CONTEXT CHECKPOINT COMPACTION.";

export const meta = {
  apiVersion: 1,
  key: "akkunyo-xingchi",
  name: "星驰 Xingchi",
  version: "0.1.0",
  author: {name: "AkkunYo"},
  description: {en: "Xingchi Responses channel and conversation round reminder", zh: "星驰 Responses 渠道和对话轮数提醒"},
  baseUrl: api,
  keyHint: {en: "Xingchi API key", zh: "填写已绑定可用分组的星驰 API Key"},
  relay: [
    {incoming_path: responses, upstream_path: api + "/responses"},
    {incoming_path: responses + "/compact", upstream_path: api + "/responses/compact"},
    {incoming_path: "/v1/models", upstream_path: api + "/models"},
  ],
  configSchema: {
    type: "object",
    properties: {
      roundLimit: {
        type: "integer", minimum: 2, maximum: 100, default: 95,
        title: {en: "Reminder round", zh: "开始提示的轮数"},
      },
    },
  },
};

function isCheckpoint(content) {
  if (typeof content === "string") return content.trimStart().startsWith(checkpoint);
  if (!Array.isArray(content)) return false;
  return content.some(part => part && (part.type === "input_text" || part.type === "text") &&
    typeof part.text === "string" && part.text.trimStart().startsWith(checkpoint));
}

function isCompacting(body, input) {
  let turn = body.client_metadata && body.client_metadata["x-codex-turn-metadata"];
  if (typeof turn === "string") {
    try { turn = JSON.parse(turn); } catch { turn = null; }
  }
  if (turn && turn.request_kind === "compaction") return true;
  const latest = input[input.length - 1];
  return latest && (latest.type === "compaction_trigger" ||
    (latest.role === "user" && isCheckpoint(latest.content)));
}

export function ingress(ctx, req) {
  // A channel-bound instance runs after the host selects its channel.
  if (!ctx.channel || ctx.channel.type !== 61 || ctx.path !== responses) {
    return {action: "continue"};
  }
  const body = req.body;
  if (!body || !Array.isArray(body.input) || !body.input.length ||
      body.previous_response_id || body.conversation || isCompacting(body, body.input)) {
    return {action: "continue"};
  }
  let users = 0;
  let replies = 0;
  let reasoning = 0;
  for (const item of body.input) {
    if (!item || typeof item !== "object") continue;
    const kind = typeof item.type === "string" ? item.type : "";
    if (kind === "compaction") {
      users = 0;
      replies = 0;
      reasoning = 0;
    } else if (kind === "reasoning") {
      reasoning++;
    } else if (((!kind || kind === "message") && item.role === "assistant") || kind.endsWith("_call")) {
      replies++;
      reasoning = 0;
    } else if (item.role || kind.endsWith("_output")) {
      // Reasoning immediately followed by a reply belongs to that same reply.
      replies += reasoning;
      reasoning = 0;
      if (item.role === "user") users++;
    }
  }
  const round = Math.max(users, replies + reasoning + 1);
  const limit = ctx.config && ctx.config.roundLimit || 95;
  if (round < limit) return {action: "continue"};
  return {
    action: "reject", code: "context_length_exceeded",
    message: "星驰当前请求预计第 " + round + " 轮，已达到 " + limit +
      " 轮提醒阈值。请使用 /compact 压缩后继续，或用 /new 新开对话。",
  };
}
