const responses = "/v1/responses";
const checkpoint = "You are performing a CONTEXT CHECKPOINT COMPACTION.";

export const meta = {
  apiVersion: 1,
  key: "akkunyo-compact",
  name: {en: "Auto Compact", zh: "自动压缩"},
  version: "0.5.0",
  author: {name: "AkkunYo"},
  description: {en: "Compact Responses history by rounds or text length and shorten long tool results", zh: "按轮数或文本长度压缩 Responses 历史，可单独精简过长的工具输出"},
  configSchema: {
    type: "object",
    properties: {
      roundLimit: {
        type: "integer", minimum: 2, maximum: 100, default: 95,
        title: {en: "Compaction round threshold", zh: "启动自动压缩的轮数"},
      },
      autoCompact: {
        type: "boolean", default: true,
        title: {en: "Automatically condense older history", zh: "自动压缩较早的对话历史"},
      },
      charLimit: {
        type: "integer", minimum: 0, maximum: 10000000, default: 160000, unit: "character",
        title: {en: "History text threshold (0 disables)", zh: "历史文本压缩阈值（0 关闭）"},
      },
      keepRecent: {
        type: "integer", minimum: 1, maximum: 80, default: 24,
        title: {en: "Recent input items to keep when merging history", zh: "合并历史时保留的近期条目数"},
      },
      toolMinChars: {
        type: "integer", minimum: 0, maximum: 10000000, default: 16000, unit: "character",
        title: {en: "Tool text threshold (0 disables)", zh: "单段工具文本压缩阈值（0 关闭）"},
      },
      retainPercent: {
        type: "integer", minimum: 10, maximum: 90, default: 50,
        title: {en: "Tool text retention target (%)", zh: "工具文本目标保留比例（%）"},
      },
      headroomUrl: {
        type: "string", format: "url", default: "",
        title: {en: "Optional Headroom /v1/compress URL", zh: "可选 Headroom /v1/compress 地址"},
        description: {en: "Leave blank for local processing. Eligible old tool text will be sent to this service.",
          zh: "留空时仅本地处理。填写后会把符合条件的旧工具文本发送到该服务。"},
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

function countRound(input) {
  let users = 0;
  let replies = 0;
  let reasoning = 0;
  for (const item of input) {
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
  return Math.max(users, replies + reasoning + 1);
}

function clip(text, max) {
  if (text.length <= max) return text;
  const head = Math.floor(max * 0.65);
  return text.slice(0, head).replace(/[\uD800-\uDBFF]$/, "") + " […] " +
    text.slice(head - max).replace(/^[\uDC00-\uDFFF]/, "");
}

function excerpt(item) {
  if (item.type && item.type !== "message") return null;
  if (item.role !== "assistant" && item.role !== "user") return null;
  const content = item.content;
  if (item.status && item.status !== "completed") return null;
  if (typeof content === "string") return clip(content.trim(), 240);
  if (!Array.isArray(content) || !content.length) return null;
  const parts = [];
  for (const part of content) {
    if (!part || (part.type !== "input_text" && part.type !== "output_text" && part.type !== "text") ||
        typeof part.text !== "string" || (part.annotations && part.annotations.length)) return null;
    parts.push(clip(part.text.trim(), 240));
  }
  return clip(parts.join(" "), 240);
}

function isTextOutput(output) {
  if (typeof output === "string") return true;
  return Array.isArray(output) && output.every(part => part && part.type === "input_text" &&
    typeof part.text === "string" && (!part.annotations || !part.annotations.length));
}

// Condense only a complete consecutive batch of calls and matching text results.
// A batch crossing the retained suffix, referencing media, or awaiting a result stays native.
function closedTools(input, start, end, protectedIds, occurrences) {
  const pending = new Map();
  const names = [];
  let pos = start;
  while (pos < end) {
    const call = input[pos];
    if (!call || (call.type !== "function_call" && call.type !== "custom_tool_call")) break;
    if (!call.call_id || occurrences.get(call.call_id) !== 2 || protectedIds.has(call.id) ||
        protectedIds.has(call.call_id) || typeof call.name !== "string" ||
        (call.status && call.status !== "completed")) return null;
    pending.set(call.call_id, call.type + "_output");
    names.push(clip(call.name, 64));
    pos++;
  }
  if (!names.length) return null;
  while (pending.size && pos < end) {
    const result = input[pos];
    if (!result || !pending.has(result.call_id) || pending.get(result.call_id) !== result.type ||
        protectedIds.has(result.id) || !isTextOutput(result.output) ||
        (result.status && result.status !== "completed")) return null;
    pending.delete(result.call_id);
    pos++;
  }
  return pending.size ? null : {end: pos, names};
}

// Keep the beginning, a sample of the middle, and the latest unique excerpts.
function digest(rows, role) {
  const unique = Array.from(rows, ([text, position]) => "[" + position + "] " + text);
  let selected = unique;
  if (unique.length > 12) {
    selected = unique.slice(0, 2);
    for (let i = 1; i <= 4; i++) {
      selected.push(unique[1 + Math.floor(i * (unique.length - 8) / 5)]);
    }
    selected.push(...unique.slice(-6));
  }
  return {role, content: "较早历史摘录（按原角色，可能省略细节）\n" + selected.join("\n")};
}

function historyWindow(input) {
  // Leave native checkpoints and the current task intact, including tool-only continuations.
  let start = 0;
  let firstUser = -1;
  let latestUser = -1;
  const protectedIds = new Set();
  const occurrences = new Map();
  for (let i = 0; i < input.length; i++) {
    const item = input[i];
    if (!item) continue;
    if (item.type === "compaction") {
      start = i + 1;
      firstUser = -1;
      latestUser = -1;
    }
    if (item.role === "user") {
      if (firstUser < 0) firstUser = i;
      latestUser = i;
    }
    if (item.type === "item_reference" && item.id) protectedIds.add(item.id);
    if (item.call_id) occurrences.set(item.call_id, (occurrences.get(item.call_id) || 0) + 1);
  }
  return {start, firstUser, latestUser, protectedIds, occurrences};
}

function compactHistory(input, window, keep) {
  const {start, firstUser, latestUser, protectedIds, occurrences} = window;
  const end = input.length - keep;
  if (end <= start) return null;
  const output = input.slice(0, start);
  let block = new Map();
  let blockStart = start;
  function record(role, text, position) {
    if (!block.has(role)) block.set(role, new Map());
    const rows = block.get(role);
    if (!rows.has(text)) rows.set(text, position + 1);
  }
  function flush(until) {
    if (until - blockStart > block.size) {
      for (const [role, rows] of block) output.push(digest(rows, role));
    } else {
      for (let i = blockStart; i < until; i++) output.push(input[i]);
    }
    block = new Map();
  }
  for (let i = start; i < end;) {
    let j = i;
    // Retire a reasoning item only along with its completed assistant step.
    while (j < end && input[j] && input[j].type === "reasoning" && !protectedIds.has(input[j].id)) j++;
    const item = input[j];
    if (j < end && item && j !== firstUser && j !== latestUser && !protectedIds.has(item.id)) {
      const text = excerpt(item);
      if (text !== null && (i === j || item.role === "assistant")) {
        record(item.role, text, j);
        i = j + 1;
        continue;
      }
      const tools = closedTools(input, j, end, protectedIds, occurrences);
      if (tools) {
        record("assistant", "已执行工具（旧调用的参数与结果已省略） " + JSON.stringify(tools.names), j);
        i = tools.end;
        continue;
      }
    }
    flush(i);
    // A protected reasoning item pins the rest of this model step as well.
    if (j > i || (item && item.type === "reasoning")) {
      while (j < end && input[j] && input[j].type === "reasoning") j++;
      while (j < end && input[j] && (input[j].role === "assistant" ||
          (typeof input[j].type === "string" && input[j].type.endsWith("_call")))) j++;
    } else if (item && (item.type === "function_call" || item.type === "custom_tool_call")) {
      // A failed batch check also pins its parallel siblings.
      while (j < end && input[j] &&
          (input[j].type === "function_call" || input[j].type === "custom_tool_call")) j++;
    }
    const next = Math.max(i + 1, j);
    for (; i < next; i++) output.push(input[i]);
    blockStart = i;
  }
  flush(end);
  for (let i = end; i < input.length; i++) output.push(input[i]);
  return output.length < input.length ? output : null;
}

function textLength(value) {
  if (typeof value === "string") return value.length;
  if (!Array.isArray(value)) return 0;
  let size = 0;
  for (const part of value) {
    if (part && typeof part.text === "string") size += part.text.length;
  }
  return size;
}

function historyChars(input, start) {
  let size = 0;
  for (let i = start; i < input.length; i++) {
    const item = input[i];
    if (!item) continue;
    if (item.role === "user" || item.role === "assistant") size += textLength(item.content);
    if (item.type === "function_call_output" || item.type === "custom_tool_call_output") {
      size += textLength(item.output);
    }
  }
  return size;
}

const toolMarker = "[auto-compact]";

// Only complete tool batches before the latest user message are eligible.
function toolFields(input, window, minChars) {
  const fields = [];
  const {start, latestUser, protectedIds, occurrences} = window;
  function select(index, part, text) {
    if (text.length >= minChars && text.length >= 64 && !text.includes(toolMarker)) {
      fields.push({index, part, text});
    }
  }
  for (let i = start; i < latestUser;) {
    const item = input[i];
    if (!item || (item.type !== "function_call" && item.type !== "custom_tool_call")) {
      i++;
      continue;
    }
    const batch = closedTools(input, i, latestUser, protectedIds, occurrences);
    if (!batch) {
      do { i++; } while (i < latestUser && input[i] &&
        (input[i].type === "function_call" || input[i].type === "custom_tool_call"));
      continue;
    }
    for (let j = i + batch.names.length; j < batch.end; j++) {
      const output = input[j].output;
      if (typeof output === "string") select(j, -1, output);
      else output.forEach((part, k) => select(j, k, part.text));
    }
    i = batch.end;
  }
  return fields;
}

function headroom(ctx, url, fields, ratio) {
  // The host permits network access at ingress only. Keep one bounded batch.
  if (!url || ctx.stage !== "ingress" || fields.length > 128) return null;
  let length = 0;
  for (const field of fields) length += field.text.length;
  if (length > 250000) return null;
  const messages = fields.map((field, i) => ({
    role: "tool", tool_call_id: "result_" + i, content: field.text,
  }));
  try {
    const response = utils.fetch({
      url, method: "POST", headers: {"Content-Type": "application/json"},
      body: JSON.stringify({model: ctx.model, messages, config: {
        mode: "lossy_inline", target_ratio: ratio, protect_recent: 0, compress_user_messages: false,
      }}),
    });
    const result = response.body;
    if (response.status !== 200 || !result || result.compression_skipped ||
        (result.ccr_hashes && result.ccr_hashes.length) ||
        !Array.isArray(result.messages) || result.messages.length !== messages.length) return null;
    for (let i = 0; i < messages.length; i++) {
      const msg = result.messages[i];
      if (!msg || msg.role !== "tool" || msg.tool_call_id !== messages[i].tool_call_id ||
          typeof msg.content !== "string" || !msg.content.trim() || msg.content.includes("[headroom:")) return null;
    }
    return result.messages;
  } catch {
    return null;
  }
}

function shortenTools(ctx, input, window, config) {
  const minChars = config.toolMinChars ?? 16000;
  if (!minChars) return input;
  const fields = toolFields(input, window, minChars);
  if (!fields.length) return input;
  const ratio = (config.retainPercent ?? 50) / 100;
  const remote = headroom(ctx, config.headroomUrl, fields, ratio);
  const output = input.slice();
  for (let i = 0; i < fields.length; i++) {
    const {index, part, text} = fields[i];
    const budget = Math.max(48, Math.floor(text.length * ratio));
    const marker = "\n" + toolMarker + "\n";
    const excerpt = remote && remote[i].content;
    let short;
    if (excerpt && excerpt.length + marker.length <= budget) {
      short = toolMarker + "\n" + excerpt;
    } else {
      const available = budget - marker.length;
      const head = Math.floor(available / 2);
      short = text.slice(0, head).replace(/[\uD800-\uDBFF]$/, "") + marker +
        text.slice(head - available).replace(/^[\uDC00-\uDFFF]/, "");
    }
    const item = input[index];
    if (part < 0) {
      output[index] = {...item, output: short};
    } else {
      if (output[index] === item) output[index] = {...item, output: item.output.slice()};
      output[index].output[part] = {...item.output[part], text: short};
    }
  }
  return output;
}

function applyCompaction(ctx, input, config, round, limit) {
  const window = historyWindow(input);
  const before = historyChars(input, window.start);
  const charLimit = config.charLimit ?? 160000;
  let output = input;
  if (round >= limit || (charLimit > 0 && before >= charLimit)) {
    const recent = config.keepRecent ?? 24;
    // Preserve the old safety margin at small round limits. A size-only merge
    // can wait until the user sends another message to close the tool chain.
    const keep = round >= limit
      ? Math.min(recent, Math.max(1, Math.floor(limit / 3)))
      : Math.max(recent, input.length - window.latestUser);
    const merged = compactHistory(input, window, keep);
    if (round >= limit) {
      if (!merged || countRound(merged) >= limit) return null;
      output = merged;
    } else if (merged && historyChars(merged, window.start) < before) {
      output = merged;
    }
  }
  output = shortenTools(ctx, output, output === input ? window : historyWindow(output), config);
  if (output === input) return {action: "continue"};
  const after = historyChars(output, window.start);
  const delta = before ? Math.round((after - before) * 100 / before) : 0;
  const change = before ? (delta > 0 ? "+" : "") + delta + "%" : "—";
  const items = input.length + " → " + output.length;
  const chars = before + " → " + after;
  return {
    action: "continue",
    notice: {
      zh: "自动压缩 · 条目 " + items + "，文本字符 " + chars + "（" + change + "）",
      en: "Auto Compact · items " + items + ", text characters " + chars + " (" + change + ")",
    },
    effects: [{type: "json.patch", ops: [{op: "replace", path: "/input", value: output}]}],
  };
}

export function ingress(ctx, req) {
  // Global instances run before channel selection. The host selects instances
  // by their global/group settings and each channel's request_plugins binding.
  if (ctx.path !== responses || ctx.format !== "openai_responses") return {action: "continue"};
  const body = req.body;
  if (!body || !Array.isArray(body.input) || !body.input.length ||
      body.previous_response_id || body.conversation || isCompacting(body, body.input)) {
    return {action: "continue"};
  }
  const round = countRound(body.input);
  const config = ctx.config || {};
  const limit = config.roundLimit || 95;
  if (config.autoCompact !== false) {
    const result = applyCompaction(ctx, body.input, config, round, limit);
    if (result) return result;
  }
  if (round < limit) return {action: "continue"};
  return {
    action: "reject", code: "context_length_exceeded",
    message: "当前请求预计第 " + round + " 轮，已达到 " + limit +
      " 轮提醒阈值。请使用 /compact 压缩后继续，或用 /new 新开对话。",
  };
}

export function outbound(ctx, req) {
  // A provider route has converted the chat body by this stage. Global
  // ingress saw the original chat protocol, so compact its Responses history now.
  if (ctx.path === "/v1/chat/completions" && ctx.format === "openai_responses") {
    return ingress({...ctx, path: responses}, req);
  }
  return {action: "continue"};
}
