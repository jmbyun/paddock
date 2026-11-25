package engine

import (
	"runtime"
	"slices"
	"testing"
)

func TestOnlyLinuxAntigravityGetsUID(t *testing.T) {
	t.Setenv("PADDOCK_IMAGE_ANTIGRAVITY_COMMAND", "")
	image, err := ResolveImage("antigravity")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"agy_acp_server"}
	if runtime.GOOS == "linux" {
		want = append(want, "--uid=")
	}
	if !slices.Equal(image.Command, want) {
		t.Fatalf("command %q, want %q", image.Command, want)
	}
}

func TestGrokUsesACPStdio(t *testing.T) {
	t.Setenv("PADDOCK_IMAGE_GROK_COMMAND", "")
	image, err := ResolveImage("grok")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"grok", "agent", "stdio"}; image.Name != "grok" || !slices.Equal(image.Command, want) {
		t.Fatalf("image = %+v, want grok with %q", image, want)
	}
}
