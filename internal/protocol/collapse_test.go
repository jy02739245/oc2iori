package protocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"opencode2api/internal/jsonutil"
)

func TestCollapseResponsesPreservesNativeOutput(t *testing.T) {
	for _, terminal := range []string{"response.completed", "response.incomplete", "response.done"} {
		t.Run(terminal, func(t *testing.T) {
			const input = "return \"你好\";\n"
			custom := map[string]any{"id": "ctc_1", "type": "custom_tool_call", "status": "completed", "call_id": "call_1", "name": "execute", "input": input}
			message := map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "Ready", "annotations": []any{}}}}
			function := map[string]any{"id": "fc_1", "type": "function_call", "status": "completed", "call_id": "call_2", "name": "read", "arguments": "{}"}
			want := map[string]any{
				"id": "resp_1", "object": "response", "created_at": 123, "model": "fixture-free", "status": "completed",
				"output": []any{custom, message, function},
				"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15},
			}
			if terminal == "response.incomplete" {
				want["status"] = "incomplete"
				want["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
			}
			stream := streamTestEvent("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1", "model": "fixture-free"}}) +
				streamTestEvent("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": "ctc_1", "type": "custom_tool_call", "call_id": "call_1", "name": "execute", "input": ""}}) +
				streamTestEvent("response.custom_tool_call_input.delta", map[string]any{"type": "response.custom_tool_call_input.delta", "item_id": "ctc_1", "output_index": 0, "delta": input}) +
				streamTestEvent("response.custom_tool_call_input.done", map[string]any{"type": "response.custom_tool_call_input.done", "item_id": "ctc_1", "output_index": 0, "input": input}) +
				streamTestEvent("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": custom}) +
				streamTestEvent(terminal, map[string]any{"type": terminal, "response": want})
			out, err := CollapseStream(strings.NewReader(stream), Responses, "fallback")
			if err != nil {
				t.Fatal(err)
			}
			expected, _ := json.Marshal(want)
			var got, normalized map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(expected, &normalized); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got["output"], normalized["output"]) {
				t.Fatalf("native output changed: got %s, want %s", out, expected)
			}
			if got["id"] != "resp_1" || got["model"] != "fixture-free" || got["status"] != want["status"] ||
				jsonutil.MapAt(got, "usage")["total_tokens"] != float64(15) ||
				!reflect.DeepEqual(got["incomplete_details"], normalized["incomplete_details"]) {
				t.Fatalf("lost response metadata: %s", out)
			}
		})
	}
}

func TestCollapseResponsesWithoutTerminalOutput(t *testing.T) {
	stream := streamTestEvent("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "delta": "hello"}) +
		streamTestEvent("response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed"}})
	out, err := CollapseStream(strings.NewReader(stream), Responses, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	items := jsonutil.SliceAt(got, "output")
	if len(items) != 1 || jsonutil.StringAt(got, "model") != "fixture" {
		t.Fatalf("lost accumulated response: %s", out)
	}
	content := jsonutil.SliceAt(items[0].(map[string]any), "content")
	if len(content) != 1 || jsonutil.StringAt(content[0].(map[string]any), "text") != "hello" {
		t.Fatalf("lost accumulated text: %s", out)
	}
}

func TestCollapseResponsesRejectsFailedOrUnterminatedStream(t *testing.T) {
	for _, stream := range []string{
		streamTestEvent("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"status": "failed", "output": []any{}, "error": map[string]any{"message": "failed"}}}),
		streamTestEvent("response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"status": "failed", "output": []any{}}}),
		strings.TrimRight(streamTestEvent("response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{}}}), "\n"),
	} {
		if out, err := CollapseStream(strings.NewReader(stream), Responses, "fixture"); err == nil {
			t.Fatalf("invalid stream succeeded: %s", out)
		}
	}
}
