package engine

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWindowsExecutable(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"agy_acp_server.exe", "npx", "npx.cmd", "only-a-script", "tool.cmd", "dotted.name.exe"} {
		if err := os.WriteFile(filepath.Join(directory, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(directory, "folder.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ command, pathext, want string }{
		{"agy_acp_server", "", "agy_acp_server.exe"},
		{"agy_acp_server", ".COM;.EXE;.BAT;.CMD", "agy_acp_server.exe"},
		{"npx", ".COM;.EXE;.BAT;.CMD", "npx.cmd"}, // not npm's shell script beside it
		{"tool.cmd", "", "tool.cmd"},
		{"dotted.name", "", "dotted.name.exe"},
		{"agy_acp_server", "EXE", "agy_acp_server.exe"},
		{"only-a-script", "", ""},
		{"folder", "", ""},
		{"agy_acp_server", ".CMD", ""},
	} {
		got, found := windowsExecutable(directory, test.command, test.pathext)
		if found != (test.want != "") || (found && got != filepath.Join(directory, test.want)) {
			t.Errorf("%s with %q: %q %t, want %q", test.command, test.pathext, got, found, test.want)
		}
	}
}

func TestInstalledBy(t *testing.T) {
	const pkg = "@agentclientprotocol/codex-acp"
	directory := t.TempDir()
	for name, test := range map[string]struct {
		text string
		want bool
	}{
		"npm.cmd":   {`"%_prog%"  "%dp0%\node_modules\@agentclientprotocol\codex-acp\dist\index.js" %*`, true},
		"npm-shim":  {`exec node "$basedir/node_modules/@agentclientprotocol/codex-acp/dist/index.js" "$@"`, true},
		"zed.cmd":   {`"%_prog%"  "%dp0%\node_modules\@zed-industries\codex-acp\bin\codex-acp.js" %*`, false},
		"other":     {"some program", false},
		"longer.js": {"node_modules/@agentclientprotocol/codex-acp-fork/index.js", false},
	} {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(test.text), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := installedBy(path, pkg); got != test.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

func TestCodexPrefersTheAdaptersOwnProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixtures are Unix's")
	}
	t.Setenv("PADDOCK_IMAGE_CODEX_COMMAND", "")
	image, err := ResolveImage("codex")
	if err != nil {
		t.Fatal(err)
	}
	for pkg, want := range map[string]string{
		"@agentclientprotocol/codex-acp": "codex-acp",
		"@zed-industries/codex-acp":      "npx", // deprecated, the same name
	} {
		root := t.TempDir()
		script := filepath.Join(root, "node_modules", filepath.FromSlash(pkg), "index.js")
		if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{script, filepath.Join(root, "npx")} {
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(script, filepath.Join(root, "codex-acp")); err != nil {
			t.Fatal(err)
		}
		command, args, err := resolveImageCommand(image, map[string]string{"PATH": root})
		if err != nil || command != filepath.Join(root, want) || (want == "codex-acp" && len(args) != 0) {
			t.Errorf("%s: %q %q %v, want %s", pkg, command, args, err, want)
		}
	}
}

func TestIsNpx(t *testing.T) {
	for command, want := range map[string]bool{"/usr/bin/npx": true, "npx.cmd": true, "NPX.CMD": true, "npm": false, "codex-acp.cmd": false} {
		if isNpx(command) != want {
			t.Errorf("%s", command)
		}
	}
}
