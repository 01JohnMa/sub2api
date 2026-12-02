package handler

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func zhipuTestMessages(n int) string {
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		parts = append(parts, fmt.Sprintf(`{"type":"message","role":%q,"content":[{"type":"input_text","text":"m%d"}]}`, role, i))
	}
	return strings.Join(parts, ",")
}

func TestPlanZhipuFallbackSanitization(t *testing.T) {
	t.Run("portable body is left untouched", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		sanitization, portable := planZhipuFallbackSanitization(body)
		require.True(t, portable)
		require.Nil(t, sanitization, "nothing to rewrite")
	})

	t.Run("opaque reasoning is dropped, conversation kept", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","include":["reasoning.encrypted_content"],"input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
			`{"type":"reasoning","id":"rs_1","encrypted_content":"ZmFrZQ==","summary":[]}]}`)
		sanitization, portable := planZhipuFallbackSanitization(body)
		require.True(t, portable)
		require.NotNil(t, sanitization)
		require.Equal(t, 1, sanitization.DroppedReasoning)
		require.False(t, gjson.GetBytes(sanitization.Body, "input.#(type==\"reasoning\")").Exists())
		require.EqualValues(t, 1, gjson.GetBytes(sanitization.Body, "input.#").Int())
		require.False(t, gjson.GetBytes(sanitization.Body, "include").Exists(), "include hint is dropped with the items")
	})

	t.Run("item_reference is dropped", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
			`{"type":"item_reference","id":"msg_previous"}]}`)
		sanitization, portable := planZhipuFallbackSanitization(body)
		require.True(t, portable)
		require.NotNil(t, sanitization)
		require.Equal(t, 1, sanitization.DroppedItemReferences)
		require.EqualValues(t, 1, gjson.GetBytes(sanitization.Body, "input.#").Int())
	})

	t.Run("paired tool call and output are kept", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"run it"}]},` +
			`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"c1","output":"ok"}]}`)
		sanitization, portable := planZhipuFallbackSanitization(body)
		require.True(t, portable)
		require.Nil(t, sanitization)
	})

	t.Run("unpaired tool items are dropped", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"run it"}]},` +
			`{"type":"function_call_output","call_id":"missing","output":"ok"}]}`)
		sanitization, portable := planZhipuFallbackSanitization(body)
		require.True(t, portable)
		require.NotNil(t, sanitization)
		require.Equal(t, 1, sanitization.DroppedToolItems)
	})

	t.Run("server-held history with full transcript is rewritten", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","previous_response_id":"resp_1","input":[` + zhipuTestMessages(12) + `]}`)
		sanitization, portable := planZhipuFallbackSanitization(body)
		require.True(t, portable)
		require.NotNil(t, sanitization)
		require.True(t, sanitization.DroppedServerHistory)
		require.False(t, gjson.GetBytes(sanitization.Body, "previous_response_id").Exists())
		require.EqualValues(t, 12, gjson.GetBytes(sanitization.Body, "input.#").Int())
	})

	t.Run("server-held history delta is not portable", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","previous_response_id":"resp_1","input":[` + zhipuTestMessages(2) + `]}`)
		_, portable := planZhipuFallbackSanitization(body)
		require.False(t, portable, "history lives on the source side")
	})

	t.Run("request that loses everything is not portable", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","input":[{"type":"reasoning","encrypted_content":"ZmFrZQ=="}]}`)
		_, portable := planZhipuFallbackSanitization(body)
		require.False(t, portable)
	})

	t.Run("background jobs stay on the source side", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.3","background":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		handler := &OpenAIGatewayHandler{}
		require.Nil(t, handler.zhipuFallback(nil, nil, "glm-5.3", body), "background is rejected before sanitization")
	})
}

func TestZhipuFallbackUsesSanitizedBody(t *testing.T) {
	f := &zhipuDeepSeekFallback{sanitize: &zhipuFallbackSanitization{Body: []byte(`{"model":"deepseek-flash"}`)}}
	require.Equal(t, `{"model":"deepseek-flash"}`, string(f.zhipuSanitizedBody([]byte(`{"model":"glm-5.3"}`))))

	plain := &zhipuDeepSeekFallback{}
	original := []byte(`{"model":"glm-5.3"}`)
	require.Equal(t, original, plain.zhipuSanitizedBody(original), "portable requests keep their body")
}

func TestPlanZhipuFallbackSanitizationKeepsNullReasoning(t *testing.T) {
	body := []byte(`{"model":"glm-5.3","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":null}]}`)
	sanitization, portable := planZhipuFallbackSanitization(body)
	require.True(t, portable)
	require.Nil(t, sanitization, "null ciphertext is portable as-is")
}
