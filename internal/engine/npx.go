package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The claude and codex adapters run through `npx -y`, and npx re-resolves the
// package on every launch: when a newer version is out it reifies the shared
// cache directory under ~/.npm/_npx/<hash>/ in place. Two launches doing that
// at once can leave npm's retired copies (".name-XXXXXXXX") behind, and npm
// names a retired copy the same way every time, so the next reify fails to
// rename onto it with ENOTEMPTY — on every launch, for good, until someone
// clears them by hand. These are the two halves of keeping that from
// happening: launches through npx are serialised until the adapter has
// answered initialize, and a launch that still fails that way has the stale
// copies cleared and is tried once more.

// npxLaunch serialises adapter start-ups that go through npx. It is held only
// until initialize answers, which is seconds, or as long as an update takes.
var npxLaunch sync.Mutex

// A retired copy younger than this may belong to an npm still at work — a
// user's own npx in a terminal — and is left alone.
const npxStaleAge = 2 * time.Minute

var npxRetired = regexp.MustCompile(`^\.[^.].*-[A-Za-z0-9]{8}$`)

// startInitialized starts an image's adapter under life, which bounds the
// process, and runs initialize on it under ctx, which bounds only the wait. It
// recovers once from a corrupted npx cache.
func startInitialized(life, ctx context.Context, image Image, cwd string, environment map[string]string) (*ACPProcess, json.RawMessage, error) {
	process, response, err := startInitializedOnce(life, ctx, image, cwd, environment)
	if err == nil || process == nil {
		return process, response, err
	}
	if image.Managed {
		stopProcess(process)
		return nil, nil, err
	}
	roots := corruptNpxCaches(process.stderrTail())
	stopProcess(process)
	if len(roots) == 0 || ctx.Err() != nil {
		return nil, nil, err
	}
	cleared := 0
	for _, root := range roots {
		cleared += clearRetiredNpxCopies(root, time.Now())
	}
	if cleared == 0 {
		return nil, nil, err
	}
	log.Printf("paddock: %s: npm left %d stale cop%s in its npx cache; cleared, retrying", image.Name, cleared, plural(cleared, "y", "ies"))
	process, response, retryErr := startInitializedOnce(life, ctx, image, cwd, environment)
	if retryErr != nil {
		if process != nil {
			stopProcess(process)
		}
		return nil, nil, fmt.Errorf("%w (retried after clearing the npx cache: %v)", err, retryErr)
	}
	return process, response, nil
}

// startInitializedOnce hands back the process even on a failed initialize, so
// the caller can read what it said before stopping it.
func startInitializedOnce(life, ctx context.Context, image Image, cwd string, environment map[string]string) (*ACPProcess, json.RawMessage, error) {
	if command, _, err := resolveImageCommand(image, environment); err == nil && !image.Managed && isNpx(command) {
		npxLaunch.Lock()
		defer npxLaunch.Unlock()
	}
	process, err := StartACP(life, image, cwd, environment)
	if err != nil {
		return nil, nil, err
	}
	response, err := process.Call(ctx, "initialize", initializeParams())
	if err != nil {
		return process, nil, err
	}
	return process, response, nil
}

func stopProcess(process *ACPProcess) {
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = process.Stop(stopCtx)
}

// corruptNpxCaches reads an adapter's stderr for npm's ENOTEMPTY rename
// failure inside an npx cache and returns the node_modules directories it
// names.
func corruptNpxCaches(lines []string) []string {
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "ENOTEMPTY") {
		return nil
	}
	seen := map[string]bool{}
	var roots []string
	for _, line := range lines {
		for _, field := range strings.Fields(line) {
			field = strings.Trim(field, `'",`)
			marker := strings.Index(field, string(filepath.Separator)+"_npx"+string(filepath.Separator))
			if marker < 0 || !filepath.IsAbs(field) {
				continue
			}
			end := strings.Index(field[marker:], string(filepath.Separator)+"node_modules")
			if end < 0 {
				continue
			}
			root := filepath.Clean(field[:marker+end] + string(filepath.Separator) + "node_modules")
			if !seen[root] {
				seen[root] = true
				roots = append(roots, root)
			}
		}
	}
	return roots
}

// clearRetiredNpxCopies removes npm's retired copies — ".name-XXXXXXXX", at
// the top of node_modules or under a scope — that are old enough not to
// belong to an npm still running. It returns how many it removed.
func clearRetiredNpxCopies(root string, now time.Time) int {
	if !strings.Contains(root, string(filepath.Separator)+"_npx"+string(filepath.Separator)) || filepath.Base(root) != "node_modules" {
		return 0
	}
	removed := 0
	visit := func(dir string) []os.DirEntry {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			if !entry.IsDir() || !npxRetired.MatchString(entry.Name()) {
				continue
			}
			info, err := entry.Info()
			if err != nil || now.Sub(info.ModTime()) < npxStaleAge {
				continue
			}
			if os.RemoveAll(filepath.Join(dir, entry.Name())) == nil {
				removed++
			}
		}
		return entries
	}
	for _, entry := range visit(root) {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "@") {
			visit(filepath.Join(root, entry.Name()))
		}
	}
	return removed
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
