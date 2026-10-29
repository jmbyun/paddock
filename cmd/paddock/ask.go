package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"gitlab.com/jmbyun/paddock/internal/api"
	"gitlab.com/jmbyun/paddock/internal/engine"
)

// defaultImages is the order `ask` tries when no image is named. It is fixed on
// purpose: choosing by what the question is about would send the same command
// to a different agent from one day to the next.
var defaultImages = []string{"claude", "codex", "opencode", "antigravity"}

// Exit codes. A script running `ask` needs to tell "the agent answered" from
// "the agent declined" from "it never got to answer" without parsing text.
const (
	exitOK         = 0
	exitError      = 1
	exitRefused    = 3
	exitLimit      = 4
	exitDenied     = 5
	exitTimeout    = 124
	exitInterrupts = 130
)

type exitStatus struct {
	code    int
	message string
}

func (e *exitStatus) Error() string { return e.message }

type askOptions struct {
	host, image, cwd, model, mode, effort, approve, output, mcp string
	jsonOutput, keep                                            bool
	timeout                                                     time.Duration
}

// askCommand asks one question and prints the answer: the one-shot counterpart
// of run + turns + stop, the way `codex exec` is to an interactive codex.
func askCommand(args []string) error {
	var opts askOptions
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.StringVar(&opts.host, "host", "", "daemon endpoint")
	fs.StringVar(&opts.image, "image", "", "image to ask; default PADDOCK_IMAGE, then the first of claude, codex, opencode, antigravity that answers")
	fs.StringVar(&opts.cwd, "cwd", "", "working directory; defaults to the current one")
	fs.StringVar(&opts.model, "model", "", "model, if the image offers it")
	fs.StringVar(&opts.model, "m", "", "shorthand for --model")
	fs.StringVar(&opts.mode, "mode", "", "session mode, if the image offers it")
	fs.StringVar(&opts.effort, "effort", "", "reasoning effort, if the image offers it")
	fs.StringVar(&opts.approve, "approve", "", "permission requests: deny, auto, or ask (default ask on a terminal, otherwise deny)")
	fs.BoolVar(&opts.jsonOutput, "json", false, "print journal events as NDJSON instead of the answer")
	fs.StringVar(&opts.output, "o", "", "also write the final answer to this file")
	fs.StringVar(&opts.mcp, "mcp", "", "ACP MCP servers as a JSON array, or @FILE")
	fs.DurationVar(&opts.timeout, "timeout", 0, "cancel the turn after this long (e.g. 5m)")
	fs.BoolVar(&opts.keep, "keep", false, "leave the instance running afterwards")

	// Accept flags after the prompt too, the way codex exec does: `paddock ask
	// "question" --image codex` is what people type.
	var words []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		words = append(words, fs.Arg(0))
		args = fs.Args()[1:]
	}

	prompt, err := readPrompt(strings.Join(words, " "))
	if err != nil {
		return err
	}
	if opts.approve == "" {
		opts.approve = "deny"
		if isTerminal(os.Stderr) && ttyAvailable() {
			opts.approve = "ask"
		}
	}
	switch opts.approve {
	case "deny", "auto", "ask":
	default:
		return fmt.Errorf("--approve must be deny, auto, or ask")
	}
	if opts.cwd == "" {
		if opts.cwd, err = os.Getwd(); err != nil {
			return err
		}
	}
	if opts.cwd, err = filepath.Abs(opts.cwd); err != nil {
		return err
	}
	servers, err := readMCPServers(opts.mcp)
	if err != nil {
		return err
	}

	images, explicit := askImages(opts.image)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.timeout)
		defer cancel()
	}

	client := api.NewClient(api.ResolveHost(opts.host))
	var failures []string
	for index, image := range images {
		result := askImage(ctx, client, image, prompt, opts, servers)
		if result.err == nil {
			return finishAsk(result, opts)
		}
		failures = append(failures, fmt.Sprintf("%s: %v", image, result.err))
		// Only a failure before the agent did anything is worth another image.
		// After it has written or acted, a second agent would answer on top of
		// half an answer, or repeat whatever the first one already did.
		if explicit || !result.retryable || ctx.Err() != nil || index == len(images)-1 {
			break
		}
		fmt.Fprintf(os.Stderr, "paddock: %s could not answer (%v); trying %s\n", image, result.err, images[index+1])
	}
	if ctx.Err() != nil {
		return interrupted(ctx)
	}
	return &exitStatus{code: exitError, message: strings.Join(failures, "; ")}
}

// askImages is the list to try, and whether it was asked for by name. A named
// image is never swapped for another: the caller meant that one.
func askImages(flagValue string) ([]string, bool) {
	if flagValue != "" {
		return []string{flagValue}, true
	}
	if env := strings.TrimSpace(os.Getenv("PADDOCK_IMAGE")); env != "" {
		var images []string
		for _, part := range strings.Split(env, ",") {
			if part = strings.TrimSpace(part); part != "" {
				images = append(images, part)
			}
		}
		return images, len(images) == 1
	}
	return defaultImages, false
}

// readPrompt takes the prompt from the arguments, from stdin when it is "-" or
// missing, and appends piped stdin to an argument prompt as a <stdin> block.
func readPrompt(argument string) (string, error) {
	piped := !isTerminal(os.Stdin)
	if argument == "" || argument == "-" {
		if !piped {
			return "", errors.New(`usage: paddock ask [OPTIONS] PROMPT (or "-" to read it from stdin)`)
		}
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		prompt := strings.TrimSpace(string(data))
		if prompt == "" {
			return "", errors.New("the prompt is empty")
		}
		return prompt, nil
	}
	if !piped {
		return argument, nil
	}
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", err
	}
	if extra := strings.TrimRight(string(data), "\n"); extra != "" {
		return argument + "\n\n<stdin>\n" + extra + "\n</stdin>", nil
	}
	return argument, nil
}

type askResult struct {
	image      string
	name       string
	sessionID  string
	answer     strings.Builder
	stopReason string
	denied     int
	err        error
	// retryable means nothing happened yet: no answer text and no tool call.
	retryable bool
}

func askImage(ctx context.Context, client *api.Client, image, prompt string, opts askOptions, servers []json.RawMessage) *askResult {
	result := &askResult{image: image, name: "ask-" + randomSuffix(), retryable: true}
	created, err := client.Create(ctx, "run", engine.CreateRequest{Name: result.name, Image: image, CWD: opts.cwd, MCPServers: servers, AutoRemove: !opts.keep})
	if err != nil {
		result.err = err
		return result
	}
	result.sessionID = created.SessionID
	if !opts.keep {
		// The daemon removes it on its own once the turn ends; stopping here
		// as well only makes it prompt when this client is the one finishing.
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.Stop(stopCtx, result.name)
		}()
	}
	if isTerminal(os.Stderr) && !opts.jsonOutput {
		fmt.Fprintf(os.Stderr, "paddock: asking %s\n", image)
	}
	applyAskConfig(ctx, client, created, opts)
	if opts.approve == "auto" {
		if _, err := client.SetAutoApprove(ctx, result.name, true); err != nil {
			result.err = err
			return result
		}
	}

	state, err := client.State(ctx, result.name)
	if err != nil {
		result.err = err
		return result
	}
	// Follow before enqueueing, from the sequence the instance is at now, so
	// nothing the turn produces can slip in between.
	stream, err := client.Events(ctx, result.name, state.LastSequence, true)
	if err != nil {
		result.err = err
		return result
	}
	defer stream.Close()
	if _, err := client.Enqueue(ctx, result.name, map[string]any{"prompt": []map[string]string{{"type": "text", "text": prompt}}}); err != nil {
		result.err = err
		return result
	}

	follower := &askFollower{ctx: ctx, client: client, opts: opts, result: result, last: state.LastSequence, skipped: map[string]bool{}}
	events := make(chan engine.JournalEvent)
	readErr := make(chan error, 1)
	go func() {
		for {
			event, err := stream.Next()
			if err != nil {
				readErr <- err
				return
			}
			events <- event
		}
	}()
	for {
		select {
		case event := <-events:
			if done := follower.handle(event); done {
				return result
			}
		case err := <-readErr:
			if result.err == nil {
				result.err = fmt.Errorf("event stream ended before the turn did: %w", err)
			}
			return result
		case <-ctx.Done():
			// Cancel the turn on the daemon's side before letting go, so the
			// agent stops working on a question nobody is waiting for.
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = client.CancelTurn(cancelCtx, result.name, true)
			cancel()
			result.retryable = false
			result.err = interrupted(ctx)
			return result
		}
	}
}

type askFollower struct {
	ctx     context.Context
	client  *api.Client
	opts    askOptions
	result  *askResult
	last    uint64
	skipped map[string]bool
}

// handle processes one journal event, first filling any gap before it: a slow
// reader can be skipped past by the daemon's live stream, and an answer with a
// hole in the middle is worse than a late one.
func (f *askFollower) handle(event engine.JournalEvent) bool {
	if event.Sequence > f.last+1 {
		if replay, err := f.client.Events(f.ctx, f.result.name, f.last, false); err == nil {
			for {
				missed, err := replay.Next()
				if err != nil || missed.Sequence >= event.Sequence {
					break
				}
				if f.process(missed) {
					replay.Close()
					return true
				}
			}
			replay.Close()
		}
	}
	if event.Sequence <= f.last {
		return false
	}
	return f.process(event)
}

func (f *askFollower) process(event engine.JournalEvent) bool {
	if event.Sequence <= f.last {
		return false
	}
	f.last = event.Sequence
	if f.opts.jsonOutput {
		data, _ := json.Marshal(event)
		fmt.Println(string(data))
	}
	var frame struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(event.Payload, &frame) != nil {
		return false
	}
	switch frame.Method {
	case "session/update":
		f.update(frame.Params)
	case "session/request_permission":
		if len(frame.ID) != 0 {
			f.permission(frame.ID, frame.Params)
		}
	case "paddock/auto-approve":
		// Auto-approve leaves what it cannot classify for a client. Here the
		// client is this command, and it has nobody to ask.
		var params struct {
			State string `json:"state"`
			ID    string `json:"id"`
		}
		if json.Unmarshal(frame.Params, &params) == nil && params.State == "skipped" {
			f.skipped[params.ID] = true
		}
	case "paddock/turn":
		var params struct {
			State      string `json:"state"`
			Message    string `json:"message"`
			StopReason string `json:"stopReason"`
		}
		if json.Unmarshal(frame.Params, &params) != nil {
			return false
		}
		switch params.State {
		case "completed":
			f.result.stopReason = params.StopReason
			return true
		case "failed":
			f.result.err = errors.New(params.Message)
			return true
		}
	case "paddock/auto-remove":
		if f.result.err == nil && f.result.stopReason == "" {
			f.result.err = errors.New("the daemon removed the instance before the turn ended")
		}
		return true
	}
	return false
}

func (f *askFollower) update(raw json.RawMessage) {
	var params struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Title         string `json:"title"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &params) != nil {
		return
	}
	switch params.Update.SessionUpdate {
	case "agent_message_chunk":
		if params.Update.Content.Type != "text" || params.Update.Content.Text == "" {
			return
		}
		f.result.retryable = false
		f.result.answer.WriteString(params.Update.Content.Text)
		if !f.opts.jsonOutput {
			fmt.Print(params.Update.Content.Text)
		}
	case "tool_call":
		f.result.retryable = false
		if !f.opts.jsonOutput && isTerminal(os.Stderr) && params.Update.Title != "" {
			fmt.Fprintf(os.Stderr, "· %s\n", params.Update.Title)
		}
	}
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// permission answers a session/request_permission. With auto approval the
// daemon answers what it can classify and this command declines the rest.
func (f *askFollower) permission(id json.RawMessage, raw json.RawMessage) {
	var params struct {
		ToolCall struct {
			Title string `json:"title"`
		} `json:"toolCall"`
		Options []permissionOption `json:"options"`
	}
	_ = json.Unmarshal(raw, &params)
	key := requestKey(id)
	if f.opts.approve == "auto" && !f.skipped[key] {
		// The daemon's answer, or its "skipped", is the next event or two.
		// Wait for it rather than racing it.
		if !f.awaitAutoApproval(key) {
			return
		}
	}
	optionID := ""
	if f.opts.approve == "ask" {
		optionID = f.askTerminal(params.ToolCall.Title, params.Options)
	}
	if optionID == "" {
		optionID = rejectOptionID(params.Options)
		f.result.denied++
		if isTerminal(os.Stderr) && !f.opts.jsonOutput {
			fmt.Fprintf(os.Stderr, "paddock: declined %q\n", params.ToolCall.Title)
		}
	}
	outcome := map[string]any{"outcome": "cancelled"}
	if optionID != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": optionID}
	}
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"outcome": outcome}}
	_ = f.client.Respond(f.ctx, f.result.name, frame)
}

// awaitAutoApproval reports whether the daemon left this request to us.
func (f *askFollower) awaitAutoApproval(key string) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		state, err := f.client.State(f.ctx, f.result.name)
		if err != nil {
			return false
		}
		pending := false
		for _, request := range state.PendingRequests {
			if request.ID == key {
				pending = true
			}
		}
		if !pending {
			return false
		}
		if f.skipped[key] {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true
}

func (f *askFollower) askTerminal(title string, options []permissionOption) string {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return ""
	}
	defer tty.Close()
	if title == "" {
		title = "the agent asks for permission"
	}
	fmt.Fprintf(tty, "\npaddock: %s\n", title)
	for index, option := range options {
		fmt.Fprintf(tty, "  %d) %s\n", index+1, firstNonEmpty(option.Name, option.OptionID))
	}
	fmt.Fprint(tty, "choose [number, empty to decline]: ")
	line, _ := bufio.NewReader(tty).ReadString('\n')
	var choice int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "%d", &choice); err != nil || choice < 1 || choice > len(options) {
		return ""
	}
	return options[choice-1].OptionID
}

var rejectWording = regexp.MustCompile(`(?i)(reject|deny|decline|cancel|no\b|never)`)

// rejectOptionID picks the option that refuses, or "" when there is none, in
// which case the request is answered "cancelled". Never the first option
// blindly: that may well be "allow".
func rejectOptionID(options []permissionOption) string {
	for _, kind := range []string{"reject_once", "reject_always"} {
		for _, option := range options {
			if option.Kind == kind {
				return option.OptionID
			}
		}
	}
	for _, option := range options {
		if rejectWording.MatchString(option.OptionID) || rejectWording.MatchString(option.Name) {
			return option.OptionID
		}
	}
	return ""
}

// applyAskConfig sets model, mode, and effort where the image offers them. An
// image that does not is told so on stderr and asked with its defaults: with
// automatic image choice, a model name only one of them knows is not an error.
func applyAskConfig(ctx context.Context, client *api.Client, instance *engine.Instance, opts askOptions) {
	wanted := []struct {
		label, value string
		ids          []string
	}{
		{"model", opts.model, []string{"model"}},
		{"mode", opts.mode, []string{"mode"}},
		{"effort", opts.effort, []string{"reasoning_effort", "effort", "thought_level"}},
	}
	var options []map[string]any
	_ = json.Unmarshal(instance.ConfigOptions, &options)
	for _, item := range wanted {
		if item.value == "" {
			continue
		}
		configID, value, ok := findConfigValue(options, item.ids, item.value)
		if !ok && item.label == "mode" {
			configID, value, ok = findMode(instance.Modes, item.value)
		}
		if !ok {
			fmt.Fprintf(os.Stderr, "paddock: %s has no %s %q; using its default\n", instance.Image, item.label, item.value)
			continue
		}
		if _, err := client.SetConfigOption(ctx, instance.Name, configID, value); err != nil {
			fmt.Fprintf(os.Stderr, "paddock: could not set %s on %s: %v\n", item.label, instance.Image, err)
		}
	}
}

func findConfigValue(options []map[string]any, ids []string, wanted string) (string, any, bool) {
	for _, option := range options {
		id, _ := option["id"].(string)
		category, _ := option["category"].(string)
		matches := false
		for _, candidate := range ids {
			if id == candidate || category == candidate {
				matches = true
			}
		}
		if !matches {
			continue
		}
		if value, ok := findOptionValue(option["options"], wanted); ok {
			return id, value, true
		}
	}
	return "", nil, false
}

// findOptionValue walks an ACP select's options, flat or grouped, matching the
// value or the display name.
func findOptionValue(raw any, wanted string) (any, bool) {
	list, _ := raw.([]any)
	for _, entry := range list {
		object, _ := entry.(map[string]any)
		if object == nil {
			continue
		}
		if nested, ok := object["options"]; ok {
			if value, found := findOptionValue(nested, wanted); found {
				return value, true
			}
			continue
		}
		value := object["value"]
		name, _ := object["name"].(string)
		if fmt.Sprint(value) == wanted || strings.EqualFold(name, wanted) {
			return value, true
		}
	}
	return nil, false
}

func findMode(raw json.RawMessage, wanted string) (string, any, bool) {
	var modes struct {
		AvailableModes []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"availableModes"`
	}
	if json.Unmarshal(raw, &modes) != nil {
		return "", nil, false
	}
	for _, mode := range modes.AvailableModes {
		if mode.ID == wanted || strings.EqualFold(mode.Name, wanted) {
			return "mode", mode.ID, true
		}
	}
	return "", nil, false
}

func finishAsk(result *askResult, opts askOptions) error {
	answer := result.answer.String()
	if !opts.jsonOutput && answer != "" && !strings.HasSuffix(answer, "\n") {
		fmt.Println()
	}
	if opts.output != "" {
		if err := os.WriteFile(opts.output, []byte(answer), 0o644); err != nil {
			return err
		}
	}
	if isTerminal(os.Stderr) && !opts.jsonOutput && result.sessionID != "" {
		fmt.Fprintf(os.Stderr, "paddock: %s session %s (continue with: paddock load --name NAME --session %s %s)\n",
			result.image, result.sessionID, result.sessionID, result.image)
	}
	switch result.stopReason {
	case "", "end_turn":
	case "refusal":
		return &exitStatus{code: exitRefused, message: "the agent refused"}
	case "max_tokens", "max_turn_requests":
		return &exitStatus{code: exitLimit, message: "the agent stopped at a limit: " + result.stopReason}
	case "cancelled":
		return &exitStatus{code: exitInterrupts, message: "the turn was cancelled"}
	}
	if result.denied > 0 {
		return &exitStatus{code: exitDenied, message: fmt.Sprintf("declined %d permission request(s); the answer may be incomplete", result.denied)}
	}
	return nil
}

func interrupted(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &exitStatus{code: exitTimeout, message: "timed out"}
	}
	return &exitStatus{code: exitInterrupts, message: "interrupted"}
}

func requestKey(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) == nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

func randomSuffix() string {
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func ttyAvailable() bool {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	tty.Close()
	return true
}
