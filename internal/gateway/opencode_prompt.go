package gateway

import (
	_ "embed"
	"strings"
	"time"

	"opencode2api/internal/config"
	wire "opencode2api/internal/protocol"
)

// The free tier accepts only agent-shaped requests, and its abuse checks expect
// the system prompt the official CLI sends. These assets are the CLI's own
// wording: the v1 text for /zen (OpenCode 1.x tool names) and the v2 text for
// /inference and /zen/go (OpenCode 2.6.7). Client-specific Code Mode catalogs
// remain in the client's instructions rather than advertising gateway tools.
//
//go:embed opencode_prompt_v1.txt
var opencodePromptV1 string

//go:embed opencode_prompt_v2.txt
var opencodePromptV2 string

//go:embed opencode_skills_v2.txt
var opencodeSkillsV2 string

// opencodePromptMarker identifies a body that already carries the official CLI
// system prompt, so a client that sends it itself is left alone.
const opencodePromptMarker = "You are opencode, an interactive CLI tool"

const opencodePromptV2Marker = "You are an AI agent running in OpenCode, a coding agent harness."

// opencodeSkills is the built-in skill listing the CLI appends after its
// environment block. It is static, so it is part of the injected prompt.
const opencodeSkills = `Skills provide specialized instructions and workflows for specific tasks.
Use the skill tool to load a skill when a task matches its description.
<available_skills>
  <skill>
    <name>customize-opencode</name>
    <description>Use ONLY when the user is editing or creating opencode's own configuration: opencode.json, opencode.jsonc, files under .opencode/, or files under ~/.config/opencode/. Also use when creating or fixing opencode agents, subagents, skills, plugins, MCP servers, or permission rules. Do not use for the user's own application code, or for any project that is not configuring opencode itself.</description>
    <location>&lt;built-in&gt;</location>
  </skill>
</available_skills>`

// opencodeEnvironment renders the <env> block the CLI puts after its base
// prompt. Only values supplied for this request describe the client; missing
// facts remain unknown without inspecting or describing the gateway's host.
func opencodeEnvironment(model string, environment *config.PromptEnvironmentConfig) string {
	apiModel := opencodeModelID(model)
	lines := []string{
		"You are powered by the model named " + apiModel + ". The exact model ID is opencode/" + apiModel,
		"Here is some useful information about the environment you are running in:",
		"<env>",
	}
	lines = append(lines, opencodeEnvironmentFields(environment)...)
	lines = append(lines, "  Today's date: "+time.Now().UTC().Format("Mon Jan 02 2006"), "</env>")
	return strings.Join(lines, "\n")
}

func opencodeModelID(model string) string {
	model = strings.TrimSpace(strings.TrimPrefix(model, "opencode/"))
	if model == "" {
		return "unknown"
	}
	return model
}

func opencodeEnvironmentFields(environment *config.PromptEnvironmentConfig) []string {
	directory, workspace, platform, gitRepo := "unknown", "unknown", "unknown", "unknown"
	if environment != nil {
		if environment.WorkingDirectory != "" {
			directory = environment.WorkingDirectory
		}
		if environment.WorkspaceRoot != "" {
			workspace = environment.WorkspaceRoot
		}
		if environment.Platform != "" {
			platform = environment.Platform
		}
		if environment.IsGitRepo != nil {
			gitRepo = "no"
			if *environment.IsGitRepo {
				gitRepo = "yes"
			}
		}
	}
	return []string{
		"  Working directory: " + directory,
		"  Workspace root folder: " + workspace,
		"  Is directory a git repo: " + gitRepo,
		"  Platform: " + platform,
	}
}

// opencodeSystemPrompt assembles the full CLI system prompt for model and the
// upstream generation's tool naming.
func opencodeSystemPrompt(model string, v1 bool, environment *config.PromptEnvironmentConfig, name string) string {
	if v1 {
		return opencodePromptV1 + opencodeEnvironment(model, environment) + "\n" + opencodeSkills
	}
	apiModel := opencodeModelID(model)
	if name = strings.TrimSpace(name); name == "" || strings.ContainsAny(name, "\r\n") {
		name = apiModel
	}
	return opencodePromptV2 + "\n# Your Model\n- Name: " + name +
		"\n- Provider ID: opencode\n- Model ID: " + apiModel + "\n\n" +
		opencodeSkillsV2 + "\nToday's date: " + time.Now().UTC().Format("Mon Jan 02 2006") +
		"\n\nHere is some useful information about the environment you are running in:\n<env>\n" +
		strings.Join(opencodeEnvironmentFields(environment), "\n") + "\n</env>"
}

// injectOfficialPrompt prepends the official CLI system prompt to a shaped
// free-tier payload. It reports whether the payload changed; a body that
// already carries the marker is left untouched, so repeated shaping cannot
// duplicate the prompt. System One payloads are not chat bodies and are never
// touched.
func injectOfficialPrompt(payload map[string]any, protocol wire.Protocol, v1 bool, environment *config.PromptEnvironmentConfig, name string) bool {
	if payload == nil || protocol == wire.SystemOne {
		return false
	}
	model, _ := payload["model"].(string)
	prompt := opencodeSystemPrompt(model, v1, environment, name)
	switch protocol {
	case wire.Chat:
		return injectChatPrompt(payload, prompt)
	case wire.Anthropic:
		if !v1 && !carriesOpenCodePrompt(payload["system"]) {
			// Messages keeps static and model-specific instructions in separate
			// text blocks. Preserve the caller's own cache controls and blocks.
			blocks := []any{
				map[string]any{"type": "text", "text": strings.TrimSpace(opencodePromptV2)},
				map[string]any{"type": "text", "text": strings.TrimSpace(strings.TrimPrefix(prompt, opencodePromptV2))},
			}
			switch system := payload["system"].(type) {
			case []any:
				blocks = append(blocks, system...)
			case string:
				if strings.TrimSpace(system) != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": system})
				}
			}
			payload["system"] = blocks
			return true
		}
		return injectAnthropicPrompt(payload, prompt)
	case wire.Responses:
		if !v1 {
			return injectV2ResponsesPrompt(payload, prompt)
		}
		return injectResponsesPrompt(payload, prompt)
	default:
		return false
	}
}

// injectChatPrompt folds every system/developer message into the single system
// message the 1.x and 2.x CLIs send, then prepends it. Client instructions keep
// their order and are separated from the official prompt by a blank line.
func injectChatPrompt(payload map[string]any, prompt string) bool {
	messages, ok := payload["messages"].([]any)
	if !ok {
		return false
	}
	kept := make([]any, 0, len(messages)+1)
	var instructions []string
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			kept = append(kept, raw)
			continue
		}
		role, _ := message["role"].(string)
		if role != "system" && role != "developer" {
			kept = append(kept, raw)
			continue
		}
		content := message["content"]
		if carriesOpenCodePrompt(content) {
			return false
		}
		for _, part := range textFragments(content) {
			if part = strings.TrimSpace(part); part != "" {
				instructions = append(instructions, part)
			}
		}
	}
	system := prompt
	if joined := strings.Join(instructions, "\n"); joined != "" {
		system += "\n\n" + joined
	}
	payload["messages"] = append([]any{map[string]any{"role": "system", "content": system}}, kept...)
	return true
}

// injectAnthropicPrompt prepends the prompt to the top-level system value,
// keeping a caller's string or block list intact after it.
func injectAnthropicPrompt(payload map[string]any, prompt string) bool {
	system, exists := payload["system"]
	if exists && carriesOpenCodePrompt(system) {
		return false
	}
	if !exists {
		payload["system"] = prompt
		return true
	}
	switch value := system.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			payload["system"] = prompt
		} else {
			payload["system"] = prompt + "\n\n" + value
		}
	case []any:
		payload["system"] = append([]any{map[string]any{"type": "text", "text": prompt}}, value...)
	default:
		payload["system"] = prompt
	}
	return true
}

// OpenCode 2.6.7 leads Responses input with a developer message. Keep the
// original conversation and any existing developer messages in order.
func injectV2ResponsesPrompt(payload map[string]any, prompt string) bool {
	if carriesOpenCodePrompt(payload["instructions"]) {
		return false
	}
	input, _ := payload["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if (item["role"] == "developer" || item["role"] == "system") && carriesOpenCodePrompt(item["content"]) {
			return false
		}
	}
	if text, ok := payload["input"].(string); ok {
		content := []any{map[string]any{"type": "input_text", "text": text}}
		input = []any{map[string]any{"type": "message", "role": "user", "content": content}}
	}
	if instructions, ok := payload["instructions"].(string); ok {
		if strings.TrimSpace(instructions) != "" {
			prompt += "\n\n" + instructions
		}
		delete(payload, "instructions")
	}
	developer := map[string]any{"type": "message", "role": "developer", "content": prompt}
	payload["input"] = append([]any{developer}, input...)
	return true
}

// injectResponsesPrompt prepends the prompt to the 1.x Responses instructions.
func injectResponsesPrompt(payload map[string]any, prompt string) bool {
	instructions, exists := payload["instructions"]
	if exists && carriesOpenCodePrompt(instructions) {
		return false
	}
	if text, ok := instructions.(string); exists && ok {
		if strings.TrimSpace(text) == "" {
			payload["instructions"] = prompt
		} else {
			payload["instructions"] = prompt + "\n\n" + text
		}
		return true
	}
	payload["instructions"] = prompt
	return true
}

// textFragments flattens a system or instruction value into its text: a plain
// string, a list of content blocks, or a block object carrying text or content.
func textFragments(value any) []string {
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []string{typed}
	case []any:
		var parts []string
		for _, item := range typed {
			parts = append(parts, textFragments(item)...)
		}
		return parts
	case map[string]any:
		if text, ok := typed["text"].(string); ok {
			return textFragments(text)
		}
		if content, ok := typed["content"]; ok {
			return textFragments(content)
		}
	}
	return nil
}

// carriesOpenCodePrompt reports whether any text inside value already contains
// the marker.
func carriesOpenCodePrompt(value any) bool {
	for _, part := range textFragments(value) {
		if strings.Contains(part, opencodePromptMarker) || strings.Contains(part, opencodePromptV2Marker) {
			return true
		}
	}
	return false
}
