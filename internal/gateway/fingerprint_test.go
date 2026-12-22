package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"opencode2api/internal/identity"
	"opencode2api/internal/jsonutil"
	"opencode2api/internal/models"
	wire "opencode2api/internal/protocol"
)

func TestOfficialPromptRecognition(t *testing.T) {
	for _, marker := range []string{opencodePromptMarker, opencodePromptV2Marker} {
		for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
			for _, content := range []any{marker + "\nClient instructions", []any{map[string]any{"type": "text", "text": marker}}} {
				payload := map[string]any{"model": "deepseek-v4.1-flash-free"}
				switch protocol {
				case wire.Chat:
					payload["messages"] = []any{map[string]any{"role": "system", "content": content}}
				case wire.Responses:
					payload["instructions"] = content
				case wire.Anthropic:
					payload["system"] = content
				}
				before, _ := json.Marshal(payload)
				if injectOfficialPrompt(payload, protocol, false, nil, "") {
					t.Fatalf("%s: recognized prompt was injected twice", protocol)
				}
				after, _ := json.Marshal(payload)
				if string(before) != string(after) {
					t.Fatalf("%s: supplied official instructions were changed", protocol)
				}
			}
		}
	}
	prompt := opencodeSystemPrompt("opencode/fixture-model", false, nil, "Fixture Model")
	for _, want := range []string{opencodePromptV2Marker, "<system-update>", "<background-result>", "Run independent tool calls in parallel.", "- Name: Fixture Model", "- Model ID: fixture-model", "<id>opencode</id>", "Working directory: unknown", "Platform: unknown"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("v2 prompt is missing %q", want)
		}
	}
	if strings.Contains(prompt, "tools.automation.") || strings.Contains(prompt, opencodePromptMarker) {
		t.Fatal("v2 prompt advertised an unavailable Code Mode catalog or retained the legacy prompt")
	}
}

func defaultToolNames(v1 bool) []string {
	return visibleOfficialNames(v1, hiddenOfficialTools(nil, v1))
}

func TestV267ToolContracts(t *testing.T) {
	wantOrder := []string{"edit", "generate_image", "generate_video", "glob", "grep", "question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "write", "execute"}
	if !reflect.DeepEqual(officialToolNames(false), wantOrder) {
		t.Fatalf("unexpected full tool order: %v", officialToolNames(false))
	}
	wantDefault := []string{"edit", "glob", "grep", "question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "write", "execute"}
	if !reflect.DeepEqual(defaultToolNames(false), wantDefault) {
		t.Fatalf("default tools differ from the 2.6.7 capture: %v", defaultToolNames(false))
	}
	for _, name := range wantOrder {
		definition, ok := officialToolDefinition(name, false)
		if !ok || definition.Description == "" || definition.Parameters == nil {
			t.Fatalf("missing captured definition for %s", name)
		}
		if strict := officialTool(wire.Chat, name, false, "darwin")["function"].(map[string]any)["strict"]; strict != false {
			t.Fatalf("%s: strict = %v", name, strict)
		}
	}
	read, _ := officialToolDefinition("read", false)
	offset := read.Parameters["properties"].(map[string]any)["offset"].(map[string]any)
	if _, exists := offset["minimum"]; exists {
		t.Fatal("read.offset retained its obsolete minimum")
	}
	if jsonutil.AnyAt(read.Parameters, "properties", "limit", "exclusiveMinimum") != float64(0) {
		t.Fatal("read.limit must be positive")
	}
	image, _ := officialToolDefinition("generate_image", false)
	if jsonutil.IntAt(image.Parameters, "properties", "images", "maxItems") != 16 ||
		jsonutil.StringAt(image.Parameters, "properties", "aspect", "type") != "string" ||
		jsonutil.StringAt(image.Parameters, "properties", "resolution", "type") != "string" {
		t.Fatal("unexpected image generation parameters")
	}
	subagent, _ := officialToolDefinition("subagent", false)
	if _, exists := subagent.Parameters["properties"].(map[string]any)["background"]; exists {
		t.Fatal("subagent retained the removed background parameter")
	}
	execute, _ := officialToolDefinition("execute", false)
	if !strings.Contains(execute.Description, "sessionID") || !strings.Contains(execute.Description, "Each call is a fresh program; nothing carries over from earlier calls.") {
		t.Fatal("execute description differs from 2.6.7")
	}
	shell := officialTool(wire.Chat, "shell", false, "darwin")["function"].(map[string]any)
	if !strings.Contains(shell["description"].(string), "on macOS using zsh") {
		t.Fatal("macOS shell does not match the captured platform")
	}
}

func TestClientPatchRemainsExecutable(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"patch": map[string]any{"type": "string"}}, "required": []any{"patch"}}
	for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
		payload := map[string]any{"tools": []any{adapterTool(protocol, "Patch", schema)}}
		renames, _ := renameAndCompleteTools(payload, protocol, false, "linux")
		name, ok := renames.Wire("Patch")
		if !ok || !strings.HasPrefix(name, wire.ClientToolPrefix) || !renames.Keep(name) || renames.Restore(name) != "Patch" {
			t.Fatalf("%s: client Patch no longer round-trips: %q", protocol, name)
		}
		tools := payload["tools"].([]any)
		parameters, _, _ := toolSchema(tools[len(tools)-1].(map[string]any), protocol)
		if !reflect.DeepEqual(parameters, schema) {
			t.Fatalf("%s: client Patch schema was replaced", protocol)
		}
		arguments, _ := renames.ToClientArguments(name, `{"patch":"fixture diff"}`)
		if arguments != `{"patch":"fixture diff"}` {
			t.Fatalf("%s: Patch arguments changed: %v", protocol, arguments)
		}
	}
}

func TestV2TraceHeaders(t *testing.T) {
	ids := identity.RequestIDs{Session: "ses_df6620b34ffexlt70EMKHXmB8i", Project: strings.Repeat("a", 40)}
	tracePattern := regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-01$`)
	b3Pattern := regexp.MustCompile(`^([0-9a-f]{32})-([0-9a-f]{16})-1-([0-9a-f]{16})$`)
	for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
		req, err := upstreamRequest(context.Background(), "https://opencode.ai/inference", protocol, []byte(`{}`), ids, "public")
		if err != nil {
			t.Fatal(err)
		}
		trace := tracePattern.FindStringSubmatch(req.Header.Get("traceparent"))
		b3 := b3Pattern.FindStringSubmatch(req.Header.Get("b3"))
		if trace == nil || b3 == nil || trace[1] != b3[1] || trace[2] != b3[2] {
			t.Fatalf("%s: inconsistent W3C/B3 tracing headers: %v", protocol, req.Header)
		}
		if req.UserAgent() != "opencode/latest/2.6.7/cli" {
			t.Fatalf("outdated v2 User-Agent: %s", req.UserAgent())
		}
		if req.Header.Get("x-opencode-session") != ids.Session || req.Header.Get("x-opencode-request") != "" {
			t.Fatal("v2 session headers changed")
		}
		other := http.Header{}
		setV2Headers(other, protocol, nil, ids)
		if other.Get("traceparent") == req.Header.Get("traceparent") {
			t.Fatal("separate upstream attempts reused a trace span")
		}
	}
}

func TestV2GzipBody(t *testing.T) {
	ids := identity.RequestIDs{Session: "ses_df6620b34ffexlt70EMKHXmB8i", Project: strings.Repeat("a", 40)}
	body := []byte(`{"model":"fixture"}`)
	req, err := upstreamRequest(context.Background(), "https://opencode.ai/inference", wire.Chat, body, ids, "public")
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("v2 Content-Encoding = %q", got)
	}
	compressed, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	req.Body.Close()
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	if !bytes.Equal(plain, body) {
		t.Fatalf("gzip round trip = %s", plain)
	}

	for _, baseURL := range []string{"https://proxy.example/inference", "https://opencode.ai/zen"} {
		req, err := upstreamRequest(context.Background(), baseURL, wire.Chat, body, ids, "public")
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("%s: Content-Encoding = %q", baseURL, got)
		}
	}
}

func TestV267OptionalMediaTools(t *testing.T) {
	for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
		for _, name := range []string{"generate_image", "generate_video"} {
			payload := map[string]any{"tools": []any{adapterTool(protocol, strings.ToUpper(name), adapterSchema(name))}}
			renames, _ := renameAndCompleteTools(payload, protocol, false, "darwin")
			tools := payload["tools"].([]any)
			if len(tools) != 13 || !reflect.DeepEqual(tools[1], officialTool(protocol, name, false, "darwin")) || renames.Restore(name) != strings.ToUpper(name) || !renames.Keep(name) {
				t.Fatalf("%s: expected just %s alongside the 12 default tools", protocol, name)
			}
		}
	}
}

func TestV267RoutesAndBetas(t *testing.T) {
	const base = "https://opencode.ai/inference"
	for protocol, path := range map[wire.Protocol]string{wire.Chat: "/openai/v1/chat/completions", wire.Responses: "/openai/v1/responses", wire.Anthropic: "/anthropic/v1/messages", wire.SystemOne: "/systemone/v1/systemone"} {
		req, err := upstreamRequest(context.Background(), base, protocol, []byte("{}"), identity.RequestIDs{}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if req.URL.String() != base+path {
			t.Fatalf("%s URL = %s", protocol, req.URL)
		}
		if protocol == wire.SystemOne && req.Header.Get("TypeSafe-Danger-Zone-Images") != "true" {
			t.Fatal("missing System One image header")
		}
		if protocol == wire.Anthropic && req.Header.Get("anthropic-beta") != "interleaved-thinking-2025-05-14" {
			t.Fatal("unexpected default Messages betas")
		}
		if got := v2EndpointPath("https://opencode.ai/zen/go", protocol); got != wire.Path(protocol) {
			t.Fatalf("Go path = %s", got)
		}
	}
	body := []byte(`{"context_management":{"edits":[{}]},"messages":[{"role":"user","content":"hello"},{"role":"system","output_config":{},"content":[{"type":"compaction"},{"type":"tool_addition"}]}],"speed":"fast","thinking":{"type":"adaptive","block_binding":{},"display":"titles"}}`)
	req, err := upstreamRequest(context.Background(), base, wire.Anthropic, body, identity.RequestIDs{}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	const want = "interleaved-thinking-2025-05-14,compact-2026-01-12,mid-conversation-output-config-2026-07-01,inline-tools-2026-09-15,fast-mode-2026-02-01,thinking-binding-controls-2026-08-01,thinking-display-titles-2026-12-01"
	if got := req.Header.Get("anthropic-beta"); got != want {
		t.Fatalf("Messages betas = %q", got)
	}
}

func TestV267CompletionLimit(t *testing.T) {
	for _, tc := range []struct {
		protocol    wire.Protocol
		field       string
		limit, want int
	}{
		{wire.Chat, "max_completion_tokens", 0, 32000},
		{wire.Chat, "max_completion_tokens", 524288, 256000},
		{wire.Anthropic, "max_tokens", 128000, 128000},
		{wire.Responses, "max_output_tokens", 8192, 8192},
	} {
		b, _ := prepareAnonymousBody([]byte(`{"model":"fixture","messages":[]}`), tc.protocol, false, nil, models.Metadata{MaxOutput: tc.limit})
		var data map[string]any
		if err := json.Unmarshal(b, &data); err != nil {
			t.Fatal(err)
		}
		if got := jsonutil.IntAt(data, tc.field); got != tc.want {
			t.Fatalf("%s = %d, want %d", tc.field, got, tc.want)
		}
		if ensureV2CompletionLimit(data, tc.protocol, 123) {
			t.Fatal("explicit output limit overwritten")
		}
	}
	payload := map[string]any{"max_tokens": 64}
	if ensureV2CompletionLimit(payload, wire.Chat, 32000) || len(payload) != 1 {
		t.Fatal("max_tokens must take precedence")
	}
}

func TestV267ResponsesInputAndFreeformTools(t *testing.T) {
	body := []byte(`{"model":"fixture","instructions":"Keep this instruction","input":"Test prompt","tools":[{"type":"custom","name":"patch","format":{"type":"grammar"}},{"type":"custom","name":"execute","format":{"type":"text"}}]}`)
	prepared, renames := prepareAnonymousBody(body, wire.Responses, false, nil, models.Metadata{})
	var payload map[string]any
	if err := json.Unmarshal(prepared, &payload); err != nil {
		t.Fatal(err)
	}
	input := jsonutil.SliceAt(payload, "input")
	if len(input) != 2 || payload["instructions"] != nil {
		t.Fatal("expected a developer and a user message")
	}
	developer := input[0].(map[string]any)
	if developer["role"] != "developer" || !strings.HasSuffix(jsonutil.StringAt(developer, "content"), "Keep this instruction") || !carriesOpenCodePrompt(developer) {
		t.Fatal("missing developer instructions")
	}
	user := input[1].(map[string]any)
	if user["role"] != "user" || strings.Join(textFragments(user), "") != "Test prompt" {
		t.Fatal("string input was lost")
	}
	if injectOfficialPrompt(payload, wire.Responses, false, nil, "") {
		t.Fatal("duplicate developer prompt")
	}
	tools := jsonutil.SliceAt(payload, "tools")
	want := []string{"glob", "grep", "patch", "question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "execute"}
	if len(tools) != len(want) {
		t.Fatalf("unexpected tool count %d", len(tools))
	}
	for i, name := range want {
		tool := tools[i].(map[string]any)
		if tool["name"] != name {
			t.Fatalf("tool %d = %v", i, tool["name"])
		}
		if name == "patch" || name == "execute" {
			if tool["type"] != "custom" || tool["format"] == nil || !renames.Keep(name) {
				t.Fatalf("%s no longer accepts freeform input", name)
			}
		} else if tool["strict"] != false {
			t.Fatalf("%s: missing strict=false", name)
		}
	}
}

func TestV267MessagesCacheControls(t *testing.T) {
	body := []byte(`{"model":"fixture","system":[{"type":"text","text":"client rules","cache_control":{"type":"ephemeral"}}],"messages":[],"tools":[{"name":"execute","cache_control":{"type":"ephemeral"}}]}`)
	prepared, _ := prepareAnonymousBody(body, wire.Anthropic, false, nil, models.Metadata{})
	var payload map[string]any
	if err := json.Unmarshal(prepared, &payload); err != nil {
		t.Fatal(err)
	}
	blocks := jsonutil.SliceAt(payload, "system")
	tools := jsonutil.SliceAt(payload, "tools")
	if len(blocks) != 3 || len(tools) != 12 || !carriesOpenCodePrompt(blocks[0]) {
		t.Fatal("unexpected Messages blocks or tools")
	}
	for _, value := range []any{blocks[2], tools[11]} {
		if jsonutil.StringAt(value.(map[string]any), "cache_control", "type") != "ephemeral" {
			t.Fatal("client cache control lost")
		}
	}
}

func TestV267GzipLength(t *testing.T) {
	const threshold = 2 * 1024 * 1024
	for _, text := range []string{strings.Repeat("a", threshold), strings.Repeat("中", threshold), strings.Repeat("🌙", threshold/2)} {
		if v2GzipLevel([]byte(text)) != gzip.DefaultCompression || v2GzipLevel([]byte(text+"a")) != gzip.BestSpeed {
			t.Fatalf("incorrect gzip threshold for %d bytes", len(text))
		}
	}
}
