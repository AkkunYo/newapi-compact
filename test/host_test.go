package providerplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/pkg/requestpatch"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type xingchiTransport func(*http.Request) (*http.Response, error)

func (transport xingchiTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return transport(r)
}

func loadXingchi(t *testing.T) *jsplugin.LoadedPlugin {
	t.Helper()
	source, err := os.ReadFile(os.Getenv("XINGCHI_PLUGIN"))
	require.NoError(t, err)
	p, err := jsplugin.CompilePlugin(string(source), jsplugin.Options{})
	require.NoError(t, err)
	return p
}

func TestXingchiConsoleModelList(t *testing.T) {
	p := loadXingchi(t)
	// rc.52 serializes an empty model list as null. Its channel picker and
	// model configuration dialog require an array, including after cloning.
	models, err := json.Marshal(p.Meta.Clone().Models)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(models), "["), "console models must serialize as an array, got %s", models)
}

func TestXingchiReminder(t *testing.T) {
	p := loadXingchi(t)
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
	run(path, body, "continue")
}

func xingchiHistory(round int, session string) []map[string]any {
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
func xingchiIngress(t *testing.T, p *jsplugin.LoadedPlugin, path string, body map[string]any, wantPatch bool) []byte {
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

func TestXingchiAutomaticCompaction(t *testing.T) {
	p := loadXingchi(t)
	const path = "/v1/responses"
	body := map[string]any{"input": xingchiHistory(94, "session-one")}
	xingchiIngress(t, p, path, body, false)
	input := xingchiHistory(95, "session-one")
	body["input"] = input
	raw := xingchiIngress(t, p, path, body, true)
	var sent struct{ Input []map[string]any }
	require.NoError(t, json.Unmarshal(raw, &sent))
	require.Contains(t, sent.Input, input[0])
	require.Equal(t, input[len(input)-1], sent.Input[len(sent.Input)-1])
	require.Less(t, len(sent.Input), len(input))
	original, err := json.Marshal(body)
	require.NoError(t, err)
	require.Less(t, len(raw), len(original))
	require.Contains(t, string(raw), "session-one")
	second := xingchiIngress(t, p, path, map[string]any{"input": xingchiHistory(130, "session-two")}, true)
	require.NotContains(t, string(second), "session-one")
	require.Equal(t, raw, xingchiIngress(t, p, path, body, true))
	xingchiIngress(t, p, path, map[string]any{"input": sent.Input}, false)
	xingchiIngress(t, p, path+"/compact", body, false)
	xingchiIngress(t, p, path, map[string]any{"input": input, "previous_response_id": "resp_0"}, false)
	xingchiIngress(t, p, path, map[string]any{"input": input, "conversation": "conv_0"}, false)
	xingchiIngress(t, p, path, map[string]any{"input": append(input, map[string]any{"type": "compaction_trigger"})}, false)
}

func TestXingchiCodexChannelCompaction(t *testing.T) {
	p := loadXingchi(t)
	for _, channelType := range []int{59, 61} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("channel=%d/stream=%v", channelType, stream), func(t *testing.T) {
				input := xingchiHistory(106, "codex-channel")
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

func TestXingchiPreservesStructuredItems(t *testing.T) {
	p := loadXingchi(t)
	input := xingchiHistory(106, "structured")
	input[4] = map[string]any{"type": "vendor_extension", "id": "opaque", "metadata": map[string]any{"state": "persist"}}
	input[5] = map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "file_id": "image_42"}}}
	input[6] = map[string]any{"role": "assistant", "id": "referenced", "content": "exact historical reply"}
	input[7] = map[string]any{"role": "system", "content": "Standing instruction"}
	input[8] = map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "A cited reply.", "annotations": []any{map[string]any{"type": "file_citation", "file_id": "file_1"}}}}}
	call := map[string]any{"type": "function_call", "id": "old_call", "call_id": "cross", "name": "read_status", "arguments": "{}"}
	output := map[string]any{"type": "function_call_output", "call_id": "cross", "output": "result"}
	input[len(input)-25], input[len(input)-24] = call, output
	input[len(input)-2] = map[string]any{"type": "item_reference", "id": "referenced"}
	raw := xingchiIngress(t, p, "/v1/responses", map[string]any{"input": input}, true)
	var sent struct{ Input []map[string]any }
	require.NoError(t, json.Unmarshal(raw, &sent))
	for _, item := range input[4:9] {
		require.Contains(t, sent.Input, item)
	}
	require.Equal(t, input[len(input)-25:], sent.Input[len(sent.Input)-25:])
}

func TestXingchiCannotCondenseImages(t *testing.T) {
	p := loadXingchi(t)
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

func TestXingchiNativeRelay(t *testing.T) {
	p := loadXingchi(t)
	const root = "https://api.xingchiapi.com/v1"
	usage := `{"input_tokens":8,"output_tokens":3,"total_tokens":11}`
	completion := `{"id":"resp_1","object":"response","model":"fixture","status":"completed","output":[],"usage":` + usage + `}`
	config := p.Meta.ChannelRelayConfig(nil, nil)
	service.InitHttpClient()
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	timeout := constant.StreamingTimeout
	constant.StreamingTimeout = 15
	t.Cleanup(func() { constant.StreamingTimeout = timeout })
	for _, test := range []struct {
		path               string
		stream             bool
		mode               int
		contentType, reply string
	}{
		{"/v1/responses", false, relayconstant.RelayModeResponses, "application/json", completion},
		{"/v1/responses", true, relayconstant.RelayModeResponses, "text/event-stream", "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + completion + "}\n\n"},
		{"/v1/responses/compact", false, relayconstant.RelayModeResponsesCompact, "application/json", `{"object":"response.compaction","id":"cmp_1","output":[{"type":"compaction","encrypted_content":"fixture"}],"usage":` + usage + `}`},
	} {
		t.Run(fmt.Sprintf("%s/stream=%v", test.path, test.stream), func(t *testing.T) {
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAIResponses, RelayMode: test.mode, RequestURLPath: test.path,
				OriginModelName: "fixture", IsStream: test.stream, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: 61,
					ChannelBaseUrl: root, ApiKey: "fixture-key", UpstreamModelName: "fixture", HeadersOverride: map[string]any{"User-Agent": "{client_header:User-Agent}"},
					ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: config}}}
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest("POST", test.path, nil)
			c.Request.Header.Set("User-Agent", "fixture-real-client")
			common.SetContextKey(c, constant.ContextKeyProviderPlugin, jsplugin.PinnedPlugin{Plugin: p})
			a := &Adaptor{}
			a.Init(info)
			var dtoReq dto.OpenAIResponsesRequest
			input := xingchiHistory(95, "relay")
			tail := []map[string]any{
				{"type": "function_call", "name": "read_status", "arguments": "{}", "call_id": "a"},
				{"type": "function_call_output", "call_id": "a", "output": "done"},
				{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": "https://fixture.invalid/test.png"}, map[string]any{"type": "input_text", "text": "What do you see?"}}},
			}
			body := map[string]any{"model": "fixture", "input": append(input, tail...), "instructions": "Use the fixture instructions.", "store": false, "stream": test.stream}
			raw := xingchiIngress(t, p, test.path, body, test.mode == relayconstant.RelayModeResponses)
			require.NoError(t, json.Unmarshal(raw, &dtoReq))
			converted, err := a.ConvertOpenAIResponsesRequest(c, info, dtoReq)
			require.NoError(t, err)
			wire, err := json.Marshal(converted)
			require.NoError(t, err)
			calls := 0
			client.Transport = xingchiTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "https://api.xingchiapi.com"+test.path, r.URL.String())
				require.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
				require.Equal(t, "fixture-real-client", r.UserAgent())
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Contains(t, string(data), `"call_id":"a"`)
				require.Contains(t, string(data), `"store":false`)
				var sent struct {
					Input        []map[string]any
					Instructions string
					Stream       bool
				}
				require.NoError(t, json.Unmarshal(data, &sent))
				require.Equal(t, body["instructions"], sent.Instructions)
				require.Equal(t, test.stream, sent.Stream)
				require.Equal(t, tail, sent.Input[len(sent.Input)-len(tail):])
				if test.mode == relayconstant.RelayModeResponses {
					require.Less(t, len(sent.Input), len(input))
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {test.contentType}}, Body: io.NopCloser(strings.NewReader(test.reply))}, nil
			})
			resp, err := a.DoRequest(c, info, bytes.NewReader(wire))
			require.NoError(t, err)
			usage, apiErr := a.DoResponse(c, resp.(*http.Response), info)
			require.Nil(t, apiErr)
			require.Equal(t, 11, usage.(*dto.Usage).TotalTokens)
			require.Contains(t, out.Body.String(), "fixture")
			require.Equal(t, 1, calls)
		})
	}
	info := &relaycommon.RelayInfo{RequestURLPath: "/v1/models", ChannelMeta: &relaycommon.ChannelMeta{ChannelType: 61, ChannelBaseUrl: root, ApiKey: "fixture-key", ChannelOtherSettings: dto.ChannelOtherSettings{AdvancedCustom: config}}}
	const models = `{"object":"list","data":[{"id":"fixture","object":"model"}]}`
	body, err := FetchModelList(context.Background(), p, info, ManagementClient{
		Override: func(http.Header, string) error { return nil },
		Send: func(r *http.Request) (*http.Response, error) {
			require.Equal(t, root+"/models", r.URL.String())
			require.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(models))}, nil
		},
	})
	require.NoError(t, err)
	require.JSONEq(t, models, string(body))
}
