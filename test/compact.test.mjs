import test from "node:test";
import assert from "node:assert/strict";
import {ingress, outbound} from "../plugin.js";

const ctx = {stage: "ingress", format: "openai_responses", path: "/v1/responses", model: "fixture"};
const user = content => ({role: "user", content});
const answer = content => ({role: "assistant", content});
const run = (input, config = {}, extra = {}) => ingress({...ctx, config}, {body: {input, ...extra}});
function patched(result) {
  assert.equal(result.action, "continue");
  assert.equal(result.effects?.[0].ops[0].path, "/input");
  return result.effects[0].ops[0].value;
}

const text = "START" + "🚀数据".repeat(800) + "END";
function history(output = text, kind = "function_call") {
  return [
    user("private task"),
    {type: kind, name: "read", arguments: "private argument", call_id: "private-id"},
    {type: kind + "_output", call_id: "private-id", output},
    answer("done"), user("latest"),
  ];
}
const tool = {toolMinChars: 1000, retainPercent: 25};

test("length threshold is inclusive, independent of rounds and protects the configured suffix", () => {
  const input = [user("first"), ...Array.from({length: 10}, (_, i) => answer(text + i)), user("last")];
  const total = input.reduce((n, item) => n + item.content.length, 0);
  const cfg = {charLimit: total, keepRecent: 3};
  assert.equal(run(input, {...cfg, charLimit: total + 1}).effects, undefined);
  const result = run(input, cfg);
  const out = patched(result);
  assert.deepEqual(out.slice(-3), input.slice(-3));
  assert.deepEqual(out[0], input[0]);
  assert.ok(out.length < input.length);
  assert.ok(result.notice.zh.includes(String(total)));
  assert.match(result.notice.en, /%/);
  assert.ok(!JSON.stringify(result.notice).includes("START"));
  assert.equal(run(out, cfg).effects, undefined);
  for (const override of [{charLimit: 0}, {autoCompact: false}]) {
    assert.deepEqual(run(input, {...cfg, ...override}), {action: "continue"});
  }
  assert.equal(run([...input, {type: "compaction"}, user("new")], cfg).effects, undefined);
  assert.equal(run([user(text), user("latest")], {charLimit: 1000}).effects, undefined);
});

test("long completed tools condense independently, including plain text arrays", () => {
  for (const kind of ["function_call", "custom_tool_call"]) {
    for (const output of [text, [{type: "input_text", text}, {type: "input_text", text: "small"}]]) {
      const input = history(output, kind);
      const before = structuredClone(input);
      const out = patched(run(input, tool));
      assert.deepEqual(input, before);
      assert.deepEqual(out[1], input[1]);
      assert.equal(out[2].call_id, input[2].call_id);
      assert.deepEqual(out.slice(3), input.slice(3));
      const short = typeof output === "string" ? out[2].output : out[2].output[0].text;
      assert.ok(short.startsWith("START") && short.endsWith("END"));
      assert.ok(short.isWellFormed() && short.length <= text.length / 4);
      if (Array.isArray(output)) assert.deepEqual(out[2].output[1], output[1]);
      assert.equal(run(out, {...tool, toolMinChars: 100}).effects, undefined);
    }
  }
  const original = history("X".repeat(24000));
  assert.equal(patched(run(original))[2].output.length, 12000);
  assert.equal(run(original, {toolMinChars: 0}).effects, undefined);
  assert.equal(run(original, {autoCompact: false}).effects, undefined);
});

test("skip active, referenced, unpaired, mixed-media and pre-checkpoint results", () => {
  const input = history();
  const mixed = [{type: "input_text", text}, {type: "input_image", file_id: "img"}];
  for (const items of [
    input.slice(0, 3), input.slice(2), history(mixed),
    history([{type: "input_text", text, annotations: [{}]}]),
    [...input, {type: "compaction"}, user("new")],
    [...input, {type: "item_reference", id: "private-id"}],
    [...input, input[1]], [input[0], {...input[1], status: "in_progress"}, ...input.slice(2)],
    [input[0], input[1], {...input[2], status: "failed"}, ...input.slice(3)],
    [...input, {type: "compaction_trigger"}],
  ]) assert.equal(run(items, tool).effects, undefined);
  for (const extra of [{previous_response_id: "id"}, {conversation: "id"},
    {client_metadata: {"x-codex-turn-metadata": '{"request_kind":"compaction"}'}}]) {
    assert.equal(run(input, tool, extra).effects, undefined);
  }
});

test("Headroom sees only tool text, validates identities and falls back locally", t => {
  const calls = [];
  let reply;
  globalThis.utils = {fetch(request) {
    const body = JSON.parse(request.body);
    calls.push(body);
    return reply(body);
  }};
  t.after(() => { delete globalThis.utils; });
  const cfg = {...tool, headroomUrl: "https://compress.example/v1/compress"};
  const input = history([{type: "input_text", text}, {type: "input_text", text: text + "x"}]);
  const local = patched(run(input, tool));
  assert.equal(calls.length, 0);
  reply = ({messages}) => ({status: 200, body: {messages: messages.map((msg, i) => ({...msg, content: "short-" + i}))}});
  const out = patched(run(input, cfg));
  assert.equal(calls.length, 1);
  assert.equal(calls[0].config.target_ratio, 0.25);
  assert.equal(calls[0].messages.length, 2);
  assert.doesNotMatch(JSON.stringify(calls[0]), /private|latest/);
  assert.match(out[2].output[1].text, /short-1/);
  for (reply of [
    () => { throw new Error("timeout"); },
    () => ({status: 503}), () => ({status: 200, body: {messages: []}}),
    ({messages}) => ({status: 200, body: {messages: messages.reverse()}}),
    ({messages}) => ({status: 200, body: {messages, compression_skipped: true}}),
    ({messages}) => ({status: 200, body: {messages, ccr_hashes: ["id"]}}),
    ({messages}) => ({status: 200, body: {messages: messages.map(m => ({...m, content: "[headroom:id]"}))}}),
  ]) assert.deepEqual(patched(run(input, cfg)), local);
  const count = calls.length;
  const converted = outbound({...ctx, stage: "outbound", path: "/v1/chat/completions", config: cfg}, {body: {input}});
  assert.deepEqual(patched(converted), local);
  assert.equal(calls.length, count);
});

test("round guard still runs when text options are off and handles historic tool batches", () => {
  const input = [user("first")];
  for (let i = 0; i < 105; i++) {
    input.push({type: "reasoning"}, {type: "function_call", name: "tool", call_id: String(i)},
      {type: "function_call_output", call_id: String(i), output: "ok"});
  }
  input.push(user("latest"));
  const out = patched(run(input, {toolMinChars: 0, charLimit: 0}));
  assert.deepEqual(out.slice(-24), input.slice(-24));
  assert.ok(out.length < 95);
  assert.equal(run(input, {autoCompact: false}).code, "context_length_exceeded");
  assert.equal(run(Array(105).fill(user([{type: "input_image"}]))).action, "reject");
  assert.equal(run([...input, user("You are performing a CONTEXT CHECKPOINT COMPACTION.")]).effects, undefined);
});

test("older low round limits still make room for an answer with default retention", () => {
  const input = [user("first")];
  for (let i = 1; i < 10; i++) input.push(answer("answer " + i), user("next " + i));
  const out = patched(run(input, {roundLimit: 10}));
  assert.deepEqual(out.slice(-3), input.slice(-3));
  assert.equal(run(out, {roundLimit: 10}).effects, undefined);
});

test("a size-only trigger leaves the tool chain after the latest request intact", () => {
  const input = [user("first"), answer("a".repeat(5000)), user("run the tool"),
    ...history().slice(1, 3), ...history().slice(1, 3).map(item => ({...item, call_id: "other"}))];
  assert.equal(run(input, {charLimit: 1000, keepRecent: 1}).effects, undefined);
});
