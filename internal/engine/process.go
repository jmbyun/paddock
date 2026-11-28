package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ACPProcess struct {
	cmd       *exec.Cmd
	tree      processTree
	stdin     io.WriteCloser
	events    chan json.RawMessage
	done      chan struct{}
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[int64]chan json.RawMessage
	subsMu    sync.Mutex
	subs      map[chan json.RawMessage]func(json.RawMessage) bool
	nextID    atomic.Int64
	waitErr   error
	// The last lines the adapter wrote to stderr, kept so a start-up failure
	// can be read for its cause.
	stderrMu   sync.Mutex
	stderr     []string
	stderrDone chan struct{}
	// owners names, for a process shared by several instances (share.go),
	// which instance sent each request, so its answer is journaled for that
	// instance alone. Unused by a process that serves one instance.
	ownersMu sync.Mutex
	owners   map[int64]string
}

const stderrTailLines = 60

func StartACP(ctx context.Context, image Image, cwd string, environment map[string]string) (*ACPProcess, error) {
	if len(image.Command) == 0 {
		return nil, errors.New("image command is empty")
	}
	command, args, err := resolveImageCommand(image, environment)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", image.Name, err)
	}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = cwd
	cmd.Env = mergeEnvironment(os.Environ(), environment)
	configureProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		if image.Managed {
			return nil, fmt.Errorf("start managed %s; repair it in Settings > Agents > Harnesses: %w", image.Name, err)
		}
		return nil, fmt.Errorf("start %s: %w", image.Name, err)
	}
	tree, err := ownProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("own %s process tree: %w", image.Name, err)
	}
	p := &ACPProcess{
		cmd:        cmd,
		tree:       tree,
		stdin:      stdin,
		events:     make(chan json.RawMessage, 256),
		done:       make(chan struct{}),
		pending:    make(map[int64]chan json.RawMessage),
		stderrDone: make(chan struct{}),
		subs:       make(map[chan json.RawMessage]func(json.RawMessage) bool),
	}
	go p.readStdout(stdout)
	go p.readStderr(stderr)
	go p.wait()
	return p, nil
}

func resolveImageCommand(image Image, environment map[string]string) (string, []string, error) {
	if image.Managed {
		if len(image.Command) == 0 || !filepath.IsAbs(image.Command[0]) {
			return "", nil, errors.New("managed executable must be an absolute path")
		}
		command := image.Command[0]
		info, err := os.Stat(command)
		if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
			return "", nil, errors.New("managed executable is unavailable; install or repair it in Settings > Agents > Harnesses")
		}
		return command, image.Command[1:], nil
	}
	// Avoid invoking npx on every launch when the adapter is already installed.
	// Concurrent npx installs share a cache and can race, leaving it unusable.
	if image.PreferredExecutable != "" {
		if command, err := resolveCommand(image.PreferredExecutable, environment); err == nil {
			return command, nil, nil
		}
	}
	if image.AdapterExecutable != "" {
		if command, err := resolveCommand(image.AdapterExecutable, environment); err == nil && installedBy(command, image.AdapterPackage) {
			return command, nil, nil
		}
	}
	command, err := resolveCommand(image.Command[0], environment)
	if err != nil {
		return "", nil, err
	}
	return command, image.Command[1:], nil
}

// resolveCommand applies the instance environment before locating an image's
// executable. os/exec normally resolves a bare command with the daemon's PATH
// before Cmd.Env is attached, which made a request-level PATH ineffective for
// user-installed npx/opencode binaries.
func resolveCommand(command string, environment map[string]string) (string, error) {
	if strings.ContainsRune(command, os.PathSeparator) {
		return command, nil
	}
	pathValue, overridden := environment["PATH"]
	if !overridden {
		return exec.LookPath(command)
	}
	for _, directory := range filepath.SplitList(pathValue) {
		if directory == "" {
			directory = "."
		}
		if runtime.GOOS == "windows" {
			extensions, ok := environment["PATHEXT"]
			if !ok {
				extensions = os.Getenv("PATHEXT")
			}
			if found, ok := windowsExecutable(directory, command, extensions); ok {
				return found, nil
			}
			continue
		}
		candidate := filepath.Join(directory, command)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in instance PATH", command)
}

// windowsExecutable finds command in directory as Windows does: by the
// extensions in PATHEXT. A file with none cannot be run there; npm leaves
// one (a shell script) beside each .cmd it makes.
func windowsExecutable(directory, command, pathext string) (string, bool) {
	if pathext == "" {
		pathext = ".com;.exe;.bat;.cmd"
	}
	var names []string
	given := filepath.Ext(command)
	for _, extension := range strings.Split(pathext, ";") {
		if extension == "" {
			continue
		}
		if !strings.HasPrefix(extension, ".") {
			extension = "." + extension
		}
		if given != "" && strings.EqualFold(given, extension) {
			names = append([]string{command}, names...)
		}
		names = append(names, command+strings.ToLower(extension))
	}
	for _, name := range names {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// shimLimit is well over what npm and pnpm write to start a package's
// program.
const shimLimit = 16 << 10

// installedBy reports whether the program at path is pkg's: a link into the
// package, or a small shim that names it.
func installedBy(path, pkg string) bool {
	mentions := func(text string) bool {
		return strings.Contains(strings.ReplaceAll(text, `\`, "/"), pkg+"/")
	}
	if target, err := filepath.EvalSymlinks(path); err == nil && mentions(target) {
		return true
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() > shimLimit {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && mentions(string(data))
}

// isNpx reports whether command is npx, which on Windows is npx.cmd.
func isNpx(command string) bool {
	name := filepath.Base(command)
	return strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), "npx")
}

func mergeEnvironment(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return append([]string{}, base...)
	}
	merged := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, found := strings.Cut(entry, "=")
		if _, replaced := overrides[key]; found && replaced {
			continue
		}
		merged = append(merged, entry)
	}
	for key, value := range overrides {
		merged = append(merged, key+"="+value)
	}
	return merged
}

func (p *ACPProcess) PID() int { return p.cmd.Process.Pid }

func (p *ACPProcess) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return p.call(ctx, "", method, params, nil)
}

func (p *ACPProcess) CallStarted(ctx context.Context, method string, params any, started chan<- struct{}) (json.RawMessage, error) {
	return p.call(ctx, "", method, params, started)
}

// CallFor is CallStarted on behalf of one of the instances sharing p: the
// answer is remembered as theirs (see ownerOf).
func (p *ACPProcess) CallFor(ctx context.Context, owner, method string, params any, started chan<- struct{}) (json.RawMessage, error) {
	return p.call(ctx, owner, method, params, started)
}

// ownerOf is the instance that sent request id through CallFor. It is kept
// a while after the answer, since the answer reaches its caller before the
// subscribers that journal it.
func (p *ACPProcess) ownerOf(id int64) string {
	p.ownersMu.Lock()
	defer p.ownersMu.Unlock()
	return p.owners[id]
}

func (p *ACPProcess) setOwner(id int64, owner string) {
	p.ownersMu.Lock()
	defer p.ownersMu.Unlock()
	if p.owners == nil {
		p.owners = make(map[int64]string)
	}
	p.owners[id] = owner
}

func (p *ACPProcess) forgetOwner(id int64) {
	time.AfterFunc(ownerMemory, func() {
		p.ownersMu.Lock()
		delete(p.owners, id)
		p.ownersMu.Unlock()
	})
}

const ownerMemory = 30 * time.Second

func (p *ACPProcess) call(ctx context.Context, owner, method string, params any, started chan<- struct{}) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	if owner != "" {
		p.setOwner(id, owner)
		defer p.forgetOwner(id)
	}
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	response := make(chan json.RawMessage, 1)
	p.pendingMu.Lock()
	p.pending[id] = response
	p.pendingMu.Unlock()
	if err := p.Write(frame); err != nil {
		p.removePending(id)
		if started != nil {
			close(started)
		}
		return nil, err
	}
	if started != nil {
		close(started)
	}
	select {
	case raw := <-response:
		return raw, nil
	case <-ctx.Done():
		p.removePending(id)
		return nil, ctx.Err()
	case <-p.done:
		return nil, fmt.Errorf("ACP process exited: %w", p.waitErr)
	}
}

func (p *ACPProcess) Write(frame any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	select {
	case <-p.done:
		return errors.New("ACP process is not running")
	default:
	}
	return json.NewEncoder(p.stdin).Encode(frame)
}

func (p *ACPProcess) Subscribe() (<-chan json.RawMessage, func()) {
	return p.SubscribeFiltered(nil)
}

// SubscribeFiltered is Subscribe for the frames keep accepts; nil keeps all.
// keep runs on the reader, in order, and must not block.
func (p *ACPProcess) SubscribeFiltered(keep func(json.RawMessage) bool) (<-chan json.RawMessage, func()) {
	ch := make(chan json.RawMessage, 256)
	p.subsMu.Lock()
	p.subs[ch] = keep
	p.subsMu.Unlock()
	return ch, func() {
		p.subsMu.Lock()
		if _, ok := p.subs[ch]; ok {
			delete(p.subs, ch)
			close(ch)
		}
		p.subsMu.Unlock()
	}
}

func (p *ACPProcess) Stop(ctx context.Context) error {
	if p == nil {
		// Logs of a shared instance come from its journal, with no process
		// of their own for the caller to stop.
		return nil
	}
	_ = p.stdin.Close()
	if err := p.tree.Stop(2 * time.Second); err != nil {
		return err
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *ACPProcess) readStdout(r io.Reader) {
	decoder := json.NewDecoder(r)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return
		}
		copyRaw := append(json.RawMessage(nil), raw...)
		p.routeResponse(copyRaw)
		p.broadcast(copyRaw)
	}
}

func (p *ACPProcess) routeResponse(raw json.RawMessage) {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method json.RawMessage `json:"method"`
	}
	// JSON-RPC request IDs belong to their sender. An agent request can
	// reuse our pending ID and must only reach the regular broadcast path.
	if json.Unmarshal(raw, &envelope) != nil || len(envelope.ID) == 0 || len(envelope.Method) != 0 {
		return
	}
	var id int64
	if json.Unmarshal(envelope.ID, &id) != nil {
		return
	}
	p.pendingMu.Lock()
	ch := p.pending[id]
	delete(p.pending, id)
	p.pendingMu.Unlock()
	if ch != nil {
		ch <- raw
	}
}

func (p *ACPProcess) broadcast(raw json.RawMessage) {
	p.subsMu.Lock()
	defer p.subsMu.Unlock()
	for ch, keep := range p.subs {
		if keep != nil && !keep(raw) {
			continue
		}
		select {
		case ch <- raw:
		default:
		}
	}
}

func (p *ACPProcess) removePending(id int64) {
	p.pendingMu.Lock()
	delete(p.pending, id)
	p.pendingMu.Unlock()
}

func (p *ACPProcess) readStderr(r io.Reader) {
	defer close(p.stderrDone)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		p.stderrMu.Lock()
		p.stderr = append(p.stderr, scanner.Text())
		if len(p.stderr) > stderrTailLines {
			p.stderr = p.stderr[len(p.stderr)-stderrTailLines:]
		}
		p.stderrMu.Unlock()
		line, _ := json.Marshal(map[string]any{"method": "paddock/process-log", "params": map[string]string{"text": scanner.Text()}})
		p.broadcast(line)
	}
}

// stderrTail returns what the adapter last wrote to stderr. If it has exited,
// it first waits briefly for the rest of that output to be read.
func (p *ACPProcess) stderrTail() []string {
	select {
	case <-p.done:
		select {
		case <-p.stderrDone:
		case <-time.After(2 * time.Second):
		}
	default:
	}
	p.stderrMu.Lock()
	defer p.stderrMu.Unlock()
	return append([]string(nil), p.stderr...)
}

func (p *ACPProcess) wait() {
	p.waitErr = p.cmd.Wait()
	close(p.done)
}
