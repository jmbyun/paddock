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
