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
	subs      map[chan json.RawMessage]struct{}
	nextID    atomic.Int64
	waitErr   error
}

func StartACP(ctx context.Context, image Image, cwd string, environment map[string]string) (*ACPProcess, error) {
	if len(image.Command) == 0 {
		return nil, errors.New("image command is empty")
	}
	cmd := exec.CommandContext(ctx, image.Command[0], image.Command[1:]...)
	cmd.Dir = cwd
	cmd.Env = append([]string{}, os.Environ()...)
	for key, value := range environment {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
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
		return nil, fmt.Errorf("start %s: %w", image.Name, err)
	}
	tree, err := ownProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("own %s process tree: %w", image.Name, err)
	}
	p := &ACPProcess{
		cmd:     cmd,
		tree:    tree,
		stdin:   stdin,
		events:  make(chan json.RawMessage, 256),
		done:    make(chan struct{}),
		pending: make(map[int64]chan json.RawMessage),
		subs:    make(map[chan json.RawMessage]struct{}),
	}
	go p.readStdout(stdout)
	go p.readStderr(stderr)
	go p.wait()
	return p, nil
}

func (p *ACPProcess) PID() int { return p.cmd.Process.Pid }

func (p *ACPProcess) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	response := make(chan json.RawMessage, 1)
	p.pendingMu.Lock()
	p.pending[id] = response
	p.pendingMu.Unlock()
	if err := p.Write(frame); err != nil {
		p.removePending(id)
		return nil, err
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
	ch := make(chan json.RawMessage, 256)
	p.subsMu.Lock()
	p.subs[ch] = struct{}{}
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
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(raw, &envelope) != nil || len(envelope.ID) == 0 {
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
	for ch := range p.subs {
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
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line, _ := json.Marshal(map[string]any{"method": "icoop/process-log", "params": map[string]string{"text": scanner.Text()}})
		p.broadcast(line)
	}
}

func (p *ACPProcess) wait() {
	p.waitErr = p.cmd.Wait()
	close(p.done)
}
