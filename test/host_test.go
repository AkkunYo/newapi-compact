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

func TestXingchiReminder(t *testing.T) {
	p := loadXingchi(t)
	config, err := p.ValidateConfig(nil)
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
	ctx.Config = json.RawMessage(`{"roundLimit":96}`)
	run(path, body, "continue") // reasoning + following function_call is a single reply
	ctx.Config = nil
	run(path, body, "reject") // restore the default without stored config
	for i := range input {
		input[i] = map[string]string{"role": "user", "content": "hello"}
	}
	run(path, map[string]any{"input": input}, "reject")
	ctx.Channel.Type = 1
	run(path, body, "continue")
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
			require.NoError(t, json.Unmarshal([]byte(`{"model":"fixture","input":[{"type":"function_call_output","call_id":"a","output":"done"}],"store":false}`), &dtoReq))
			dtoReq.Stream = &test.stream
			converted, err := a.ConvertOpenAIResponsesRequest(c, info, dtoReq)
			require.NoError(t, err)
			wire, err := json.Marshal(converted)
			require.NoError(t, err)
			client.Transport = xingchiTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "https://api.xingchiapi.com"+test.path, r.URL.String())
				require.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
				require.Equal(t, "fixture-real-client", r.UserAgent())
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Contains(t, string(data), `"call_id":"a"`)
				require.Contains(t, string(data), `"store":false`)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {test.contentType}}, Body: io.NopCloser(strings.NewReader(test.reply))}, nil
			})
			resp, err := a.DoRequest(c, info, bytes.NewReader(wire))
			require.NoError(t, err)
			usage, apiErr := a.DoResponse(c, resp.(*http.Response), info)
			require.Nil(t, apiErr)
			require.Equal(t, 11, usage.(*dto.Usage).TotalTokens)
			require.Contains(t, out.Body.String(), "fixture")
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
