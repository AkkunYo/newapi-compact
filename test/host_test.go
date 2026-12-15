package requestplugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/pkg/requestpatch"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/stretchr/testify/require"
)

func loadCompactor(t *testing.T) *jsplugin.LoadedPlugin {
	t.Helper()
	source, err := os.ReadFile(os.Getenv("COMPACTOR_PLUGIN"))
	require.NoError(t, err)
	p, err := jsplugin.CompilePlugin(string(source), jsplugin.Options{})
	require.NoError(t, err)
	return p
}

func TestCompactorRequestOnlyMetadata(t *testing.T) {
	p := loadCompactor(t)
	require.True(t, p.Meta.HasTransformPart())
	require.False(t, p.Meta.HasProviderPart())
	require.Empty(t, p.Meta.BaseURL)
	require.Empty(t, p.Meta.Models)
	require.Nil(t, p.Meta.Scope)
	require.Equal(t, "akkunyo-compact", p.Meta.Key)
}

func TestCompactorServiceAndUsageNotice(t *testing.T) {
	source, err := os.ReadFile(os.Getenv("COMPACTOR_PLUGIN"))
	require.NoError(t, err)
	plugin, err := jsplugin.DefaultRegistry.Register(string(source), jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key)) })
	previous, err := common.Marshal(request_plugin_setting.GetInstances())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(previous)}))
	})
	text := strings.Repeat("sample log ", 1600)
	received := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if r.Method != "POST" || r.URL.Path != "/v1/compress" || json.NewDecoder(r.Body).Decode(&payload) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- payload
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"messages":[{"role":"tool","tool_call_id":"result_0","content":"compressed log"}]}`)
	}))
	defer server.Close()
	body, err := common.Marshal(map[string]any{"model": "fixture", "input": []map[string]any{
		{"role": "user", "content": "private task"},
		{"type": "function_call", "call_id": "private_id", "name": "read", "arguments": "{}"},
		{"type": "function_call_output", "call_id": "private_id", "output": text},
		{"role": "user", "content": "latest"},
	}})
	require.NoError(t, err)
	for _, url := range []string{"", server.URL + "/v1/compress"} {
		cfg, err := common.Marshal(map[string]any{"headroomUrl": url})
		require.NoError(t, err)
		instances, err := common.Marshal([]request_plugin_setting.Instance{{
			ID: "rp_tool", Plugin: plugin.Meta.Key, Enabled: true, Global: true, Config: cfg,
		}})
		require.NoError(t, err)
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(instances)}))
		result := NewPlan().Run(context.Background(), Call{Stage: StageIngress, Format: "openai_responses",
			Path: "/v1/responses", Model: "fixture", Body: body})
		require.Nil(t, result.Failed)
		require.Nil(t, result.Rejected)
		require.Len(t, result.Record, 1)
		require.Contains(t, result.Record[0].Notice["zh"], fmt.Sprint(len(text)+len("private task")+len("latest")))
		require.NotContains(t, result.Record[0].Notice["zh"], "sample log")
		require.Contains(t, string(result.Body), "private_id")
		require.Contains(t, string(result.Body), "[auto-compact]")
		if url == "" {
			require.Empty(t, received)
			require.Contains(t, string(result.Body), "sample log")
		} else {
			require.Contains(t, string(result.Body), "compressed log")
			require.Len(t, received, 1)
			payload := <-received
			require.Equal(t, []any{map[string]any{"role": "tool", "tool_call_id": "result_0", "content": text}}, payload["messages"])
		}
	}
}

func TestCompactorReminder(t *testing.T) {
	p := loadCompactor(t)
	config, err := p.ValidateConfig(json.RawMessage(`{"autoCompact":false}`))
	require.NoError(t, err)
	ctx := jsplugin.TransformContext{Stage: "ingress", Format: "openai_responses",
		Channel: &jsplugin.TransformChannel{ID: 1, Type: 61}, Path: "/v1/responses", Config: config}
	run := func(path string, body any, want string) {
		t.Helper()
		ctx.Path = path
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		result, err := p.CallTransform(context.Background(), ctx, jsplugin.TransformRequest{Body: raw})
		require.NoError(t, err)
		require.Equal(t, want, result.Action)
		if want == "reject" {
			require.Equal(t, "context_length_exceeded", result.Code)
			require.Contains(t, result.Message, "/compact")
		}
	}
	const path = "/v1/responses"
	input := []map[string]string{}
	for i := 0; i < 93; i++ {
		input = append(input, map[string]string{"role": "assistant", "content": "ok"})
	}
	input = append(input, map[string]string{"type": "function_call_output"})
	run(path, map[string]any{"input": input}, "continue")
	input = append(input, map[string]string{"type": "reasoning"})
	run(path, map[string]any{"input": input}, "reject")
	run(path, map[string]any{"input": append(input, map[string]string{"role": "user"})}, "reject")
	input = append(input, map[string]string{"type": "function_call"})
	body := map[string]any{"input": input}
	run(path, body, "reject")
	run(path, body, "reject")
	run(path+"/compact", body, "continue")
	run(path, map[string]any{"input": append(input, map[string]string{"role": "user", "content": "You are performing a CONTEXT CHECKPOINT COMPACTION."})}, "continue")
	run(path, map[string]any{"input": input, "client_metadata": map[string]string{"x-codex-turn-metadata": `{"request_kind":"compaction"}`}}, "continue")
	run(path, map[string]any{"input": "next", "previous_response_id": "resp_1"}, "continue")
	run(path, map[string]any{"input": input, "previous_response_id": "resp_1"}, "continue")
	run(path, map[string]any{"input": input, "conversation": map[string]string{"id": "conv_1"}}, "continue")
	run(path, map[string]any{"input": append(input, map[string]string{"type": "compaction"}, map[string]string{"role": "user"})}, "continue")
	ctx.Config = json.RawMessage(`{"roundLimit":96,"autoCompact":false}`)
	run(path, body, "continue") // reasoning + following function_call is a single reply
	ctx.Config = config
	run(path, body, "reject")
	for i := range input {
		input[i] = map[string]string{"role": "user", "content": "hello"}
	}
	run(path, map[string]any{"input": input}, "reject")
	ctx.Channel.Type = 1
	run(path, body, "reject")
}

func compactorHistory(round int, session string) []map[string]any {
	input := []map[string]any{{"role": "developer", "content": "Always preserve model instructions."}}
	for i := 1; i < round; i++ {
		input = append(input,
			map[string]any{"role": "user", "content": fmt.Sprintf("%s request %d: %s", session, i, strings.Repeat("historical details. ", 60))},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("%s reply %d", session, i)},
		)
	}
	return append(input, map[string]any{"role": "user", "content": session + " latest question"})
}

// Apply the same JSON Patch decoder and implementation that the host uses for ingress.
func compactorIngress(t *testing.T, p *jsplugin.LoadedPlugin, path string, body map[string]any, wantPatch bool) []byte {
	t.Helper()
	ctx := jsplugin.TransformContext{Stage: "ingress", Format: "openai_responses", Path: path,
		Channel: &jsplugin.TransformChannel{ID: 1, Type: 61}}
	cfg, err := p.ValidateConfig(nil)
	require.NoError(t, err)
	ctx.Config = cfg
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	result, err := p.CallTransform(context.Background(), ctx, jsplugin.TransformRequest{Body: raw})
	require.NoError(t, err)
	require.Equal(t, "continue", result.Action, result.Message)
	if !wantPatch && len(result.Effects) == 0 {
		return raw
	}
	effects, err := requestpatch.DecodeTransformEffects(result.Effects, requestpatch.EffectJSONPatch)
	require.NoError(t, err)
	if !wantPatch {
		require.Empty(t, effects)
		return raw
	}
	require.Len(t, effects, 1)
	require.Len(t, effects[0].Ops, 1)
	require.Equal(t, "replace", effects[0].Ops[0].Op)
	require.Equal(t, "/input", effects[0].Ops[0].Path)
	patched, _, err := requestpatch.Apply(raw, nil, effects, nil)
	require.NoError(t, err)
	return patched
}

func TestCompactorAutomaticCompaction(t *testing.T) {
	p := loadCompactor(t)
	const path = "/v1/responses"
	body := map[string]any{"input": compactorHistory(94, "session-one")}
	compactorIngress(t, p, path, body, false)
	input := compactorHistory(95, "session-one")
	body["input"] = input
	raw := compactorIngress(t, p, path, body, true)
	var sent struct{ Input []map[string]any }
	require.NoError(t, json.Unmarshal(raw, &sent))
	require.Contains(t, sent.Input, input[0])
	require.Equal(t, input[len(input)-1], sent.Input[len(sent.Input)-1])
	require.Less(t, len(sent.Input), len(input))
	original, err := json.Marshal(body)
	require.NoError(t, err)
	require.Less(t, len(raw), len(original))
	require.Contains(t, string(raw), "session-one")
	second := compactorIngress(t, p, path, map[string]any{"input": compactorHistory(130, "session-two")}, true)
	require.NotContains(t, string(second), "session-one")
	require.Equal(t, raw, compactorIngress(t, p, path, body, true))
	compactorIngress(t, p, path, map[string]any{"input": sent.Input}, false)
	compactorIngress(t, p, path+"/compact", body, false)
	compactorIngress(t, p, path, map[string]any{"input": input, "previous_response_id": "resp_0"}, false)
	compactorIngress(t, p, path, map[string]any{"input": input, "conversation": "conv_0"}, false)
	compactorIngress(t, p, path, map[string]any{"input": append(input, map[string]any{"type": "compaction_trigger"})}, false)
}

func TestCompactorHistoricalToolResults(t *testing.T) {
	p := loadCompactor(t)
	for _, kind := range []string{"function_call", "custom_tool_call"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", kind, stream), func(t *testing.T) {
				input := []map[string]any{{"role": "user", "content": "Remember the original task."}}
				for i := 0; i < 163; i++ {
					callID := fmt.Sprintf("call_%d", i)
					call := map[string]any{"type": kind, "call_id": callID, "name": "fixture", "status": "completed"}
					if kind == "function_call" {
						call["arguments"] = "{}"
					} else {
						call["input"] = "fixture input"
					}
					input = append(input,
						map[string]any{"type": "reasoning", "id": fmt.Sprintf("reason_%d", i)},
						call,
						map[string]any{"type": kind + "_output", "call_id": callID, "output": []any{
							map[string]any{"type": "input_text", "text": fmt.Sprintf("Tool result %d", i)},
						}},
					)
					if i%4 == 3 {
						input = append(input, map[string]any{"role": "developer", "content": "Preserve the original task constraints."})
					}
				}
				// Real histories can contain images and calls that are still awaiting a result.
				image := input[3]
				image["output"] = []any{
					map[string]any{"type": "input_text", "text": "Screenshot result"},
					map[string]any{"type": "input_image", "file_id": "screenshot"},
				}
				imageCall, imageReasoning := input[2], input[1]
				pending := map[string]any{"type": kind, "call_id": "pending", "name": "await_result", "status": "in_progress"}
				input = append(input, pending, map[string]any{"role": "user", "content": "Continue the original task."})
				body := map[string]any{"model": "fixture", "stream": stream, "input": input}
				raw := compactorIngress(t, p, "/v1/responses", body, true)
				var sent struct {
					Model  string
					Stream bool
					Input  []map[string]any
				}
				require.NoError(t, json.Unmarshal(raw, &sent))
				require.Equal(t, "fixture", sent.Model)
				require.Equal(t, stream, sent.Stream)
				require.Less(t, len(sent.Input), len(input))
				for _, retained := range []map[string]any{input[0], imageReasoning, imageCall, image, pending} {
					require.Contains(t, sent.Input, retained)
				}
				require.Equal(t, input[len(input)-24:], sent.Input[len(sent.Input)-24:])
				compactorIngress(t, p, "/v1/responses", map[string]any{"input": sent.Input}, false)
			})
		}
	}
}

func TestCompactorToolOutputProtection(t *testing.T) {
	p := loadCompactor(t)
	for _, tc := range []struct {
		name    string
		output  any
		protect bool
	}{
		{"string", "completed result", false},
		{"text_array", []any{map[string]any{"type": "input_text", "text": "completed result"}}, false},
		{"empty_array", []any{}, false},
		{"image", []any{map[string]any{"type": "input_image", "file_id": "image"}}, true},
		{"file", []any{map[string]any{"type": "input_file", "file_id": "file"}}, true},
		{"unknown", []any{map[string]any{"type": "future_content", "text": "opaque"}}, true},
		{"annotations", []any{map[string]any{"type": "input_text", "text": "cited", "annotations": []any{map[string]any{"type": "citation"}}}}, true},
		{"missing_text", []any{map[string]any{"type": "input_text"}}, true},
		{"null", []any{nil}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := compactorHistory(165, tc.name)
			call := map[string]any{"type": "function_call", "call_id": "fixture_call", "name": "fixture", "arguments": "{}"}
			output := map[string]any{"type": "function_call_output", "call_id": "fixture_call", "output": tc.output}
			input[4], input[5] = call, output
			raw := compactorIngress(t, p, "/v1/responses", map[string]any{"input": input}, true)
			var sent struct{ Input []map[string]any }
			require.NoError(t, json.Unmarshal(raw, &sent))
			if tc.protect {
				require.Contains(t, sent.Input, call)
				require.Contains(t, sent.Input, output)
			} else {
				require.NotContains(t, sent.Input, call)
				require.NotContains(t, sent.Input, output)
			}
		})
	}
}

func TestCompactorResponsesAcrossChannelTypes(t *testing.T) {
	p := loadCompactor(t)
	for _, channelType := range []int{1, 59, 60, 61} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("channel=%d/stream=%v", channelType, stream), func(t *testing.T) {
				input := compactorHistory(106, "codex-channel")
				raw, err := json.Marshal(map[string]any{"model": "fixture", "input": input, "stream": stream})
				require.NoError(t, err)
				config, err := p.ValidateConfig(nil)
				require.NoError(t, err)
				ctx := jsplugin.TransformContext{Stage: "ingress", Format: "openai_responses",
					Path: "/v1/responses", Channel: &jsplugin.TransformChannel{ID: 34, Type: channelType}, Config: config}
				result, err := p.CallTransform(context.Background(), ctx, jsplugin.TransformRequest{Body: raw})
				require.NoError(t, err)
				require.Equal(t, "continue", result.Action)
				effects, err := requestpatch.DecodeTransformEffects(result.Effects, requestpatch.EffectJSONPatch)
				require.NoError(t, err)
				require.Len(t, effects, 1)
				patched, _, err := requestpatch.Apply(raw, nil, effects, nil)
				require.NoError(t, err)
				var sent struct {
					Model  string
					Stream bool
					Input  []map[string]any
				}
				require.NoError(t, json.Unmarshal(patched, &sent))
				require.Equal(t, "fixture", sent.Model)
				require.Equal(t, stream, sent.Stream)
				require.Less(t, len(sent.Input), 95)
				require.Equal(t, input[len(input)-1], sent.Input[len(sent.Input)-1])
				ctx.Config = json.RawMessage(`{"roundLimit":95,"autoCompact":false}`)
				result, err = p.CallTransform(context.Background(), ctx, jsplugin.TransformRequest{Body: raw})
				require.NoError(t, err)
				require.Equal(t, "reject", result.Action)
			})
		}
	}
}

func TestCompactorPreservesStructuredItems(t *testing.T) {
	p := loadCompactor(t)
	input := compactorHistory(106, "structured")
	input[4] = map[string]any{"type": "vendor_extension", "id": "opaque", "metadata": map[string]any{"state": "persist"}}
	input[5] = map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "file_id": "image_42"}}}
	input[6] = map[string]any{"role": "assistant", "id": "referenced", "content": "exact historical reply"}
	input[7] = map[string]any{"role": "system", "content": "Standing instruction"}
	input[8] = map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "A cited reply.", "annotations": []any{map[string]any{"type": "file_citation", "file_id": "file_1"}}}}}
	call := map[string]any{"type": "function_call", "id": "old_call", "call_id": "cross", "name": "read_status", "arguments": "{}"}
	output := map[string]any{"type": "function_call_output", "call_id": "cross", "output": "result"}
	input[len(input)-25], input[len(input)-24] = call, output
	input[len(input)-2] = map[string]any{"type": "item_reference", "id": "referenced"}
	raw := compactorIngress(t, p, "/v1/responses", map[string]any{"input": input}, true)
	var sent struct{ Input []map[string]any }
	require.NoError(t, json.Unmarshal(raw, &sent))
	for _, item := range input[4:9] {
		require.Contains(t, sent.Input, item)
	}
	require.Equal(t, input[len(input)-25:], sent.Input[len(sent.Input)-25:])
}

func TestCompactorCannotCondenseImages(t *testing.T) {
	p := loadCompactor(t)
	var input []map[string]any
	for i := 0; i < 95; i++ {
		input = append(input, map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "file_id": fmt.Sprintf("file_%d", i)}}})
	}
	raw, err := json.Marshal(map[string]any{"input": input})
	require.NoError(t, err)
	ctx := jsplugin.TransformContext{Stage: "ingress", Format: "openai_responses", Path: "/v1/responses", Channel: &jsplugin.TransformChannel{ID: 1, Type: 61}}
	result, err := p.CallTransform(context.Background(), ctx, jsplugin.TransformRequest{Body: raw})
	require.NoError(t, err)
	require.Equal(t, "reject", result.Action)
	require.Equal(t, "context_length_exceeded", result.Code)
	require.Empty(t, result.Effects)
}

func TestCompactorGlobalAndChannelSelection(t *testing.T) {
	source, err := os.ReadFile(os.Getenv("COMPACTOR_PLUGIN"))
	require.NoError(t, err)
	plugin, err := jsplugin.DefaultRegistry.Register(string(source), jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key)) })
	previous, err := common.Marshal(request_plugin_setting.GetInstances())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(previous)}))
	})
	for _, tc := range []struct {
		name                   string
		global, bound, enabled bool
		format, path           string
		models                 []string
		wantEarly, wantLate    bool
	}{
		{"global_before_channel_selection", true, false, true, "openai_responses", "/v1/responses", nil, true, false},
		{"channel_binding", false, true, true, "openai_responses", "/v1/responses", nil, false, true},
		{"unbound_channel", false, false, true, "openai_responses", "/v1/responses", nil, false, false},
		{"global_and_bound_once", true, true, true, "openai_responses", "/v1/responses", nil, true, false},
		{"disabled", true, true, false, "openai_responses", "/v1/responses", nil, false, false},
		{"other_protocol", true, true, true, "openai", "/v1/chat/completions", nil, false, false},
		{"converted_responses_body", false, true, true, "anthropic", "/v1/responses", nil, false, false},
		{"native_compact", true, true, true, "openai_responses", "/v1/responses/compact", nil, false, false},
		{"model_filter", true, true, true, "openai_responses", "/v1/responses", []string{"other-model"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instances, err := common.Marshal([]request_plugin_setting.Instance{{
				ID: "rp_existing", Name: "Long conversation compaction", Plugin: plugin.Meta.Key,
				Enabled: tc.enabled, Global: tc.global, Models: tc.models,
				Config: json.RawMessage(`{"autoCompact":true,"roundLimit":95}`),
			}})
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(instances)}))
			original, err := common.Marshal(map[string]any{"model": "fixture", "input": compactorHistory(106, tc.name), "stream": true})
			require.NoError(t, err)
			plan := NewPlan()
			call := Call{Stage: StageIngress, Format: tc.format, Path: tc.path, Model: "fixture", Group: "admin", Body: original}
			early := plan.Run(context.Background(), call)
			require.Nil(t, early.Failed)
			require.Nil(t, early.Rejected)
			require.Equal(t, tc.wantEarly, string(early.Body) != string(original))
			call.Late, call.Body = true, early.Body
			call.Channel = &jsplugin.TransformChannel{ID: 45, Type: 59}
			if tc.bound {
				call.Bound = []string{"rp_existing"}
			}
			late := plan.Run(context.Background(), call)
			require.Nil(t, late.Failed)
			require.Nil(t, late.Rejected)
			require.Equal(t, tc.wantLate, string(late.Body) != string(early.Body))
			if tc.wantEarly || tc.wantLate {
				var sent struct {
					Model  string
					Stream bool
					Input  []map[string]any
				}
				require.NoError(t, common.Unmarshal(late.Body, &sent))
				require.Equal(t, "fixture", sent.Model)
				require.True(t, sent.Stream)
				require.Less(t, len(sent.Input), 95)
				require.Contains(t, string(late.Body), tc.name+" latest question")
				require.Len(t, append(early.Record, late.Record...), 1)
			}
		})
	}
}

func TestCompactorConvertedChatAfterIngress(t *testing.T) {
	source, err := os.ReadFile(os.Getenv("COMPACTOR_PLUGIN"))
	require.NoError(t, err)
	plugin, err := jsplugin.DefaultRegistry.Register(string(source), jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key)) })
	previous, err := common.Marshal(request_plugin_setting.GetInstances())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(previous)}))
	})
	for _, global := range []bool{false, true} {
		t.Run(fmt.Sprintf("global=%v", global), func(t *testing.T) {
			instances, err := common.Marshal([]request_plugin_setting.Instance{{
				ID: "rp_converted", Plugin: plugin.Meta.Key, Enabled: true, Global: global,
				Config: json.RawMessage(`{"autoCompact":true,"roundLimit":95}`),
			}})
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(instances)}))
			plan := NewPlan()
			clientBody := []byte(`{"model":"fixture","stream":true,"messages":[{"role":"user","content":"Continue"}]}`)
			early := plan.Run(context.Background(), Call{Stage: StageIngress, Format: "openai", Path: "/v1/chat/completions", Model: "fixture", Body: clientBody})
			require.Nil(t, early.Failed)
			require.Equal(t, clientBody, early.Body)
			converted, err := common.Marshal(map[string]any{"model": "fixture", "stream": true, "input": compactorHistory(106, "converted-chat")})
			require.NoError(t, err)
			call := Call{Stage: StageOutbound, Format: "openai_responses", Path: "/v1/chat/completions", Model: "fixture", Body: converted,
				Channel: &jsplugin.TransformChannel{ID: 45, Type: 61}, Bound: []string{"rp_converted"}}
			result := plan.Run(context.Background(), call)
			require.Nil(t, result.Failed)
			require.Nil(t, result.Rejected)
			require.NotEqual(t, string(converted), string(result.Body))
			var sent struct {
				Model  string
				Stream bool
				Input  []map[string]any
			}
			require.NoError(t, common.Unmarshal(result.Body, &sent))
			require.Equal(t, "fixture", sent.Model)
			require.True(t, sent.Stream)
			require.Less(t, len(sent.Input), 95)
			require.Contains(t, string(result.Body), "converted-chat latest question")
		})
	}
}
