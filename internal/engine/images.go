package engine

import (
	"fmt"
	"os"
	"strings"
)

type Image struct {
	Name    string
	Command []string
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
	default:
		return Image{}, fmt.Errorf("unsupported image %q", name)
	}

	envName := "ICOOP_IMAGE_" + strings.ToUpper(name) + "_COMMAND"
	if override := strings.TrimSpace(os.Getenv(envName)); override != "" {
		command = strings.Fields(override)
	}
	return Image{Name: name, Command: command}, nil
}
