package engine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func managedAgentsDir() string {
	if dir := os.Getenv("PADDOCK_MANAGED_AGENTS_DIR"); dir != "" {
		return dir
	}
	if home := os.Getenv("IMRS_BASE_HOME"); home != "" {
		return filepath.Join(home, "agents")
	}
	if runtime.GOOS == "windows" {
		if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
			return filepath.Join(dir, "imrs", "agents")
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".imrs", "agents")
}

// Only the installed image layout is accepted through the managed route.
// The request cannot select an arbitrary executable or pass arbitrary flags.
func validateManagedCommand(image string, argv []string) error {
	fail := errors.New("invalid or unavailable managed adapter path; repair the installation in Settings > Agents > Harnesses")
	root := managedAgentsDir()
	if !filepath.IsAbs(root) {
		return fail
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fail
	}
	inTree := func(path, folder string, tail ...string) bool {
		if !filepath.IsAbs(path) {
			return false
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(rel) {
			return false
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != len(tail)+2 || parts[0] != folder || !slices.Equal(parts[2:], tail) {
			return false
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil || real != filepath.Join(realRoot, rel) {
			return false
		}
		info, err := os.Stat(real)
		return err == nil && info.Mode().IsRegular()
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	switch image {
	case "codex", "claude":
		if len(argv) != 2 {
			return fail
		}
		adapter := image + "-acp"
		if image == "claude" {
			adapter = "claude-agent-acp"
		}
		node := []string{"bin", "node"}
		if runtime.GOOS == "windows" {
			node = []string{"node.exe"}
		}
		if inTree(argv[0], "node", node...) && inTree(argv[1], image, "node_modules", "@agentclientprotocol", adapter, "dist", "index.js") {
			return nil
		}
	case "kilo":
		if len(argv) == 2 && argv[1] == "acp" && inTree(argv[0], image, "kilo"+ext) {
			return nil
		}
	case "copilot":
		if len(argv) == 3 && argv[1] == "--acp" && argv[2] == "--stdio" && inTree(argv[0], image, "copilot"+ext) {
			return nil
		}
	case "opencode":
		if len(argv) == 2 && argv[1] == "acp" && inTree(argv[0], image, "bin", "opencode"+ext) {
			return nil
		}
	case "grok":
		if len(argv) == 3 && argv[1] == "agent" && argv[2] == "stdio" && inTree(argv[0], image, "bin", "grok"+ext) {
			return nil
		}
	case "antigravity":
		file := "agy_acp_server.par"
		args := []string{}
		if runtime.GOOS == "windows" {
			file = "agy_acp_server.exe"
		} else if runtime.GOOS == "linux" {
			args = []string{"--uid="}
		}
		if slices.Equal(argv[1:], args) && inTree(argv[0], image, file) {
			return nil
		}
	}
	return fail
}
