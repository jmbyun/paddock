package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type Image struct {
	Name                string
	Command             []string
	PreferredExecutable string
}

func ResolveImage(name string) (Image, error) {
	var command []string
	switch name {
	case "claude":
		command = []string{"npx", "-y", "--package", "@agentclientprotocol/claude-agent-acp", "claude-agent-acp"}
	case "codex":
		command = []string{"npx", "-y", "--package", "@agentclientprotocol/codex-acp", "codex-acp"}
	case "opencode":
		command = []string{"opencode", "acp"}
	case "antigravity":
		// Google's own ACP server, a binary from the ACP registry rather than an
		// npm package, so it is found on PATH like opencode. The agy CLI itself
		// has no ACP mode.
		command = []string{"agy_acp_server", "--uid="}
	default:
		return Image{}, fmt.Errorf("unsupported image %q", name)
	}

	envName := "PADDOCK_IMAGE_" + strings.ToUpper(name) + "_COMMAND"
	if override := strings.TrimSpace(os.Getenv(envName)); override != "" {
		if strings.HasPrefix(override, "[") {
			if err := json.Unmarshal([]byte(override), &command); err != nil {
				return Image{}, fmt.Errorf("parse %s as JSON argv: %w", envName, err)
			}
		} else {
			command = strings.Fields(override)
		}
		return Image{Name: name, Command: command}, nil
	}
	preferred := ""
	if name == "claude" || name == "codex" {
		preferred = name + "-agent-acp"
	}
	return Image{Name: name, Command: command, PreferredExecutable: preferred}, nil
}
