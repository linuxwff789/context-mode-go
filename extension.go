// Package contextmode is the PiG Go extension wrapper around internal/core.
// It registers the nine ctx_* tools and the context-mode lifecycle hooks.
package contextmode

import (
	"strings"

	"github.com/Pi-in-Go/PiG/extensions/sdk"

	"github.com/linuxwff789/context-mode-go/internal/core"
)

// Extension builds the context-mode Go extension; PiG calls it once at load.
func Extension() *sdk.Extension {
	e := sdk.New("context-mode-go")
	c := &core.Core{}
	registerTools(e, c)
	registerEvents(e, c)
	return e
}

func envOf(ctx sdk.Context) core.Env {
	sid, _ := ctx.GetSessionID()
	return core.Env{SessionID: sid, Cwd: ctx.Cwd(), Agent: "pig"}
}

func registerTools(e *sdk.Extension, c *core.Core) {
	schemas := core.ToolSchemas()
	for _, name := range core.ToolOrder {
		toolName := name
		desc := core.ToolDescriptions[toolName]
		schema := sdk.Schema(schemas[toolName])
		e.Tool(toolName, desc, schema, func(ctx sdk.Context, params map[string]any) (any, error) {
			res := c.Dispatch(envOf(ctx), toolName, params)
			return sdk.ToolResult{Content: res.Text, IsError: res.IsError, Details: res.Details}, nil
		})
	}
}

func registerEvents(e *sdk.Extension, c *core.Core) {
	e.OnEvent("before_agent_start", func(ctx sdk.Context, data map[string]any) (any, error) {
		payload := c.BeforeAgentStartPayload(envOf(ctx))
		if payload != "" {
			applySystemPrompt(data, payload)
		}
		return nil, nil
	})

	e.OnEvent("input", func(ctx sdk.Context, data map[string]any) (any, error) {
		text, _ := data["text"].(string)
		if strings.TrimSpace(text) != "" {
			c.HookInput(envOf(ctx), text)
		}
		return nil, nil
	})

	e.OnEvent("tool_call", func(ctx sdk.Context, data map[string]any) (any, error) {
		env := envOf(ctx)
		name, _ := data["toolName"].(string)
		input, _ := data["input"].(map[string]any)
		if input == nil {
			input = map[string]any{}
		}
		blocked, reason := core.DecideToolCall(env.Cwd, name, input)
		if blocked {
			return map[string]any{"block": true, "reason": reason}, nil
		}
		return nil, nil
	})

	e.OnEvent("tool_result", func(ctx sdk.Context, data map[string]any) (any, error) {
		env := envOf(ctx)
		name, _ := data["toolName"].(string)
		input, _ := data["input"].(map[string]any)
		if input == nil {
			input = map[string]any{}
		}
		text := contentText(data["content"])
		if text == "" {
			return nil, nil
		}
		callID, _ := data["toolCallId"].(string)
		res, replaced := c.EncodeToolResult(env, name, input, text, callID)
		if !replaced {
			return nil, nil
		}
		blocks := []any{map[string]any{"type": "text", "text": res.Text}}
		data["content"] = blocks
		return map[string]any{"content": blocks}, nil
	})

	e.OnEvent("session_compact", func(ctx sdk.Context, _ map[string]any) (any, error) {
		_ = c.HookCompact(envOf(ctx))
		return nil, nil
	})

	e.OnEvent("agent_end", func(ctx sdk.Context, _ map[string]any) (any, error) {
		return nil, nil
	})

	e.OnSessionShutdown(func(ctx sdk.Context, _ map[string]any) (any, error) {
		return nil, nil
	})
}

// applySystemPrompt injects payload into the systemPromptOptions sections when
// the host provides them (Pi's preferred path), else appends to systemPrompt.
func applySystemPrompt(data map[string]any, payload string) {
	if spo, ok := data["systemPromptOptions"].(map[string]any); ok {
		if _, hasForce := spo["forceSystemPrompt"]; !hasForce {
			switch sections := spo["sections"].(type) {
			case *sdk.SystemPromptSections:
				if sections != nil {
					sections.Set(core.SectionName, payload)
					return
				}
			case map[string]any:
				sections[core.SectionName] = payload
				return
			}
		}
	}
	if sp, ok := data["systemPrompt"].(string); ok {
		if strings.Contains(sp, payload) {
			return
		}
		data["systemPrompt"] = sp + "\n\n" + payload
	}
}

func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, part := range c {
			if m, ok := part.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "text" {
					if s, ok := m["text"].(string); ok {
						parts = append(parts, s)
					}
				}
			}
		}
		return strings.Join(parts, "")
	case []map[string]any:
		var parts []string
		for _, m := range c {
			if t, _ := m["type"].(string); t == "text" {
				if s, ok := m["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "")
	}
	return ""
}
