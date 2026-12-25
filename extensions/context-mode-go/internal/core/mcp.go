package core

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// ServeMCP runs a minimal MCP stdio server exposing the ctx_* tools. It exists
// so the Go port can be compared against the official server.mjs with the same
// client harness, and for direct MCP use outside PiG.
func (c *Core) ServeMCP(in io.Reader, out io.Writer, cwd, agent, session string) error {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if agent == "" {
		agent = "mcp"
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.ID == nil || string(req.ID) == "null" {
			// notification
			continue
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "initialize":
			reply["result"] = map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
				"serverInfo":      map[string]any{"name": "context-mode-go", "version": Version},
				"instructions":    Instructions,
			}
		case "tools/list":
			schemas := ToolSchemas()
			tools := make([]any, 0, len(ToolOrder))
			for _, name := range ToolOrder {
				tools = append(tools, map[string]any{
					"name":        name,
					"description": ToolDescriptions[name],
					"inputSchema": schemas[name],
				})
			}
			reply["result"] = map[string]any{"tools": tools}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Arguments == nil {
				p.Arguments = map[string]any{}
			}
			res := c.Dispatch(Env{SessionID: session, Cwd: cwd, Agent: agent}, p.Name, p.Arguments)
			reply["result"] = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": res.Text}},
				"isError": res.IsError,
			}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
		}
		if err := enc.Encode(reply); err != nil {
			return fmt.Errorf("write reply: %w", err)
		}
	}
	return scanner.Err()
}
