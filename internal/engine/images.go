package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
)

type Image struct {
	Name                string
	Command             []string
	Managed             bool
	PreferredExecutable string
	// AdapterExecutable is the program AdapterPackage installs. It is used
	// only when it is that package's: the deprecated
	// @zed-industries/codex-acp installs a program of the same name.
	AdapterExecutable string
	AdapterPackage    string
}

func ResolveImage(name string) (Image, error) {
	var command []string
	switch name {
	case "claude":
		command = []string{"npx", "-y", "--package", "@agentclientprotocol/claude-agent-acp", "claude-agent-acp"}
	case "codex":
		command = []string{"npx", "-y", "--package", "@agentclientprotocol/codex-acp", "codex-acp"}
	case "kilo":
		command = []string{"kilo", "acp"}
	case "copilot":
		command = []string{"copilot", "--acp", "--stdio"}
	case "opencode":
		command = []string{"opencode", "acp"}
	case "grok":
		command = []string{"grok", "agent", "stdio"}
	case "antigravity":
		// Google's own ACP server, a binary from the ACP registry rather than an
		// npm package, so it is found on PATH like opencode. The agy CLI itself
		// has no ACP mode.
		command = []string{"agy_acp_server"}
		// The registry gives --uid= for Linux alone; on Windows the server
		// refuses to start with it.
		if runtime.GOOS == "linux" {
			command = append(command, "--uid=")
		}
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
	resolved := Image{Name: name, Command: command}
	if name == "claude" || name == "codex" {
		resolved.PreferredExecutable = name + "-agent-acp"
	}
	if name == "codex" {
		// Unlike claude's, the package does not name its program *-agent-acp.
		resolved.AdapterExecutable = "codex-acp"
		resolved.AdapterPackage = "@agentclientprotocol/codex-acp"
	}
	return resolved, nil
}
