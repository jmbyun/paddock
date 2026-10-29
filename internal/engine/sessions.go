package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Session is a conversation that already exists in an agent's own history
// store. paddock does not own it and never writes to it. A stopped instance
// leaves its provider session behind, and this is how a client finds the way
// back to one: enough to tell one conversation from another in a picker.
type Session struct {
	SessionID string    `json:"sessionId"`
	Image     string    `json:"image"`
	CWD       string    `json:"cwd"`
	Title     string    `json:"title,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
	// LoadSession is what the image answered on its last initialize, absent
	// until an instance of that image has run in this daemon generation. A
	// client that has it can tell a resumable session from one the agent will
	// refuse; a client that does not gets the same answer from the attempt.
	LoadSession *bool `json:"loadSession,omitempty"`
}

// SessionQuery scopes a lookup. CWD is the load-bearing one: ACP scopes
// session/list to a working directory, every agent organises its history the
// same way, and "which conversation was I having about this project" is the
// question a client is really asking.
type SessionQuery struct {
	Images []string
	CWD    string
	Limit  int
}

const (
	defaultSessionLimit = 50
	maxSessionLimit     = 500
	// sessionHeadBytes bounds one history file. Everything a picker needs —
	// the session ID, the working directory, the opening prompt — is written
	// before the first agent reply, and a transcript carrying an attachment is
	// not worth reading to the end to discover that.
	sessionHeadBytes = 256 << 10
	// A query stops at whichever of these it reaches first, per image. They
	// exist for the working directory with little in it: without them, asking
	// for one reads every transcript the account has ever written before
	// admitting there are none. Candidates are ordered newest first, so a
	// budget only ever costs the oldest sessions.
	sessionScanBudget = 600
	sessionScanBytes  = 16 << 20
	sessionTitleRunes = 160
	// sessionListTimeout bounds the image that answers over ACP rather than
	// from disk, where starting an adapter is seconds rather than milliseconds.
	sessionListTimeout = 60 * time.Second
)

// scanBudget is what one image's scan has left to spend.
type scanBudget struct {
	files int
	bytes int64
}

func (b *scanBudget) spent() bool { return b.files <= 0 || b.bytes <= 0 }

// sessionImages is every image whose past conversations can be offered back.
var sessionImages = []string{"claude", "codex", "opencode", "antigravity"}

// Sessions reports conversations that can be reopened, newest activity first.
//
// The images divide on where the answer comes from, and this is the seam. claude
// and codex write transcripts paddock reads directly, which costs nothing and
// works with no agent running. opencode and antigravity keep their history in
// stores that are none of paddock's business, so they are asked over ACP
// instead, at the price of an adapter process per call. All of them sit behind
// this one call so that a client never has to know which image is which. The
// images are asked at once, so a listing waits for the slowest adapter rather
// than for every adapter in turn.
//
// An image that cannot answer is left out rather than failing the listing: one
// uninstalled agent should not cost the others their sessions. A client that
// named exactly one image is the exception, and is owed the reason.
func (m *Manager) Sessions(ctx context.Context, query SessionQuery) ([]Session, error) {
	if query.Limit <= 0 {
		query.Limit = defaultSessionLimit
	}
	if query.Limit > maxSessionLimit {
		query.Limit = maxSessionLimit
	}
	if query.CWD != "" {
		query.CWD = filepath.Clean(query.CWD)
	}
	images := query.Images
	if len(images) == 0 {
		images = sessionImages
	}
	type answer struct {
		sessions []Session
		err      error
	}
	answers := make([]answer, len(images))
	var wg sync.WaitGroup
	for index, image := range images {
		wg.Go(func() {
			found, err := m.sessionsFor(ctx, image, query)
			answers[index] = answer{found, err}
		})
	}
	wg.Wait()
	sessions := []Session{}
	for _, answer := range answers {
		if answer.err != nil {
			if len(query.Images) == 1 {
				return nil, answer.err
			}
			continue
		}
		sessions = append(sessions, answer.sessions...)
	}
	sort.SliceStable(sessions, func(i, j int) bool { return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt) })
	if len(sessions) > query.Limit {
		sessions = sessions[:query.Limit]
	}
	for index := range sessions {
		if supported, known := m.LoadSupport(sessions[index].Image); known {
			sessions[index].LoadSession = &supported
		}
	}
	return sessions, nil
}

func (m *Manager) sessionsFor(ctx context.Context, image string, query SessionQuery) ([]Session, error) {
	switch image {
	case "claude":
		return scanClaudeSessions(query), nil
	case "codex":
		return scanCodexSessions(query), nil
	case "opencode", "antigravity":
		return m.askSessions(ctx, image, query)
	}
	return nil, fmt.Errorf("image %q has no session history paddock can read", image)
}

// askSessions gets the list from the agent instead of from disk. opencode's
// history lives in a database and antigravity's in its own trajectory files,
// and reading another program's store is a promise about its format that
// paddock should not make; ACP already has the question.
//
// session/list is scoped to a working directory — in every agent that offers
// it — so this needs one and says so, rather than returning an empty list that
// a client would read as "no previous conversations".
func (m *Manager) askSessions(ctx context.Context, name string, query SessionQuery) ([]Session, error) {
	if query.CWD == "" {
		return nil, fmt.Errorf("listing %s sessions needs a cwd", name)
	}
	image, err := ResolveImage(name)
	if err != nil {
		return nil, err
	}
	// Started under m.ctx rather than the request's, so a client that hangs up
	// mid-question does not leave the adapter half-killed by two owners; the
	// timeout below is what bounds the wait.
	process, err := StartACP(m.ctx, image, query.CWD, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = process.Stop(stopCtx)
	}()
	askCtx, cancel := context.WithTimeout(ctx, sessionListTimeout)
	defer cancel()
	initialized, err := process.Call(askCtx, "initialize", initializeParams())
	if err != nil {
		return nil, err
	}
	capabilities := parseInitialize(initialized)
	m.recordLoadSupport(name, capabilities.LoadSession)
	response, err := process.Call(askCtx, "session/list", map[string]any{"cwd": query.CWD})
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Result struct {
			Sessions []struct {
				SessionID string    `json:"sessionId"`
				CWD       string    `json:"cwd"`
				Title     string    `json:"title"`
				CreatedAt time.Time `json:"createdAt"`
				UpdatedAt time.Time `json:"updatedAt"`
			} `json:"sessions"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return nil, err
	}
	if len(envelope.Error) != 0 {
		return nil, fmt.Errorf("%s refused session/list: %s", name, envelope.Error)
	}
	sessions := make([]Session, 0, len(envelope.Result.Sessions))
	for _, listed := range envelope.Result.Sessions {
		if listed.SessionID == "" {
			continue
		}
		cwd := query.CWD
		if listed.CWD != "" {
			cwd = filepath.Clean(listed.CWD)
		}
		sessions = append(sessions, Session{
			SessionID: listed.SessionID,
			Image:     name,
			CWD:       cwd,
			Title:     cleanSessionTitle(listed.Title),
			CreatedAt: listed.CreatedAt.UTC(),
			UpdatedAt: listed.UpdatedAt.UTC(),
		})
		if len(sessions) >= query.Limit {
			break
		}
	}
	return sessions, nil
}

// claudeHome and codexHome follow the agents' own overrides rather than
// inventing paddock-specific ones, so a client pointed at an alternative
// configuration directory scans the store that agent will actually use.
func claudeHome() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return dir
	}
	return userPath(".claude")
}

func codexHome() string {
	if dir := strings.TrimSpace(os.Getenv("CODEX_HOME")); dir != "" {
		return dir
	}
	return userPath(".codex")
}

func userPath(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, name)
}

type historyFile struct {
	path     string
	modified time.Time
}

// collectHistoryFiles walks a store and orders every transcript by last write.
// Ordering by modification rather than by name or by directory keeps a session
// that was reopened months after it started at the top where the user left it.
// Stat is the cheap half of this: reading the files is what the budget bounds.
func collectHistoryFiles(root string, match func(name string) bool) []historyFile {
	var files []historyFile
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !match(entry.Name()) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		files = append(files, historyFile{path: path, modified: info.ModTime().UTC()})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].modified.After(files[j].modified) })
	return files
}

func collectSessions(files []historyFile, query SessionQuery, read func(historyFile, *scanBudget) (Session, bool)) []Session {
	budget := &scanBudget{files: sessionScanBudget, bytes: sessionScanBytes}
	sessions := make([]Session, 0, query.Limit)
	for _, file := range files {
		if len(sessions) >= query.Limit || budget.spent() {
			break
		}
		budget.files--
		session, ok := read(file, budget)
		if !ok {
			continue
		}
		if query.CWD != "" && session.CWD != query.CWD {
			continue
		}
		sessions = append(sessions, session)
	}
	return sessions
}

// forEachHeadLine reads the opening of a JSONL transcript and charges what it
// read to the budget. It stops when the callback is satisfied, at the cap, or
// at the end of the file, and it drops a final line cut short by the cap
// instead of handing it to the caller half-parsed.
func forEachHeadLine(path string, budget *scanBudget, visit func(line []byte) bool) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	allowance := int64(sessionHeadBytes)
	if budget.bytes < allowance {
		allowance = budget.bytes
	}
	counter := &countingReader{reader: io.LimitReader(file, allowance)}
	defer func() { budget.bytes -= counter.read }()
	reader := bufio.NewReader(counter)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		if !visit(line) {
			return
		}
	}
}

type countingReader struct {
	reader io.Reader
	read   int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.read += int64(n)
	return n, err
}

func cleanSessionTitle(text string) string {
	title := strings.Join(strings.Fields(text), " ")
	runes := []rune(title)
	if len(runes) > sessionTitleRunes {
		return strings.TrimRight(string(runes[:sessionTitleRunes]), " ") + "…"
	}
	return title
}

// --- claude -----------------------------------------------------------------

type claudeRecord struct {
	Type        string          `json:"type"`
	SessionID   string          `json:"sessionId"`
	CWD         string          `json:"cwd"`
	Timestamp   time.Time       `json:"timestamp"`
	AITitle     string          `json:"aiTitle"`
	IsSidechain bool            `json:"isSidechain"`
	Message     json.RawMessage `json:"message"`
}

func scanClaudeSessions(query SessionQuery) []Session {
	root := filepath.Join(claudeHome(), "projects")
	jsonl := func(name string) bool { return strings.HasSuffix(name, ".jsonl") }
	// claude files a transcript under a directory named for its working
	// directory with the separators turned into dashes. Going straight there
	// turns a scoped query into a handful of files instead of the whole store.
	// The naming is claude's to change, so a miss falls back to the walk that
	// was always correct — and each transcript's own cwd is still what decides
	// whether it belongs in the answer.
	if query.CWD != "" {
		project := filepath.Join(root, strings.ReplaceAll(query.CWD, string(filepath.Separator), "-"))
		if files := collectHistoryFiles(project, jsonl); len(files) > 0 {
			if sessions := collectSessions(files, query, readClaudeSession); len(sessions) > 0 {
				return sessions
			}
		}
	}
	return collectSessions(collectHistoryFiles(root, jsonl), query, readClaudeSession)
}

func readClaudeSession(file historyFile, budget *scanBudget) (Session, bool) {
	session := Session{
		Image:     "claude",
		SessionID: strings.TrimSuffix(filepath.Base(file.path), ".jsonl"),
		UpdatedAt: file.modified,
	}
	var prompt string
	forEachHeadLine(file.path, budget, func(line []byte) bool {
		var record claudeRecord
		if json.Unmarshal(line, &record) != nil {
			return true
		}
		if record.SessionID != "" {
			session.SessionID = record.SessionID
		}
		if session.CWD == "" && record.CWD != "" {
			session.CWD = filepath.Clean(record.CWD)
		}
		if session.CreatedAt.IsZero() && !record.Timestamp.IsZero() {
			session.CreatedAt = record.Timestamp.UTC()
		}
		switch {
		case record.Type == "ai-title" && record.AITitle != "":
			// The agent's own title for the conversation beats its opening
			// line, so it wins wherever both are in reach.
			session.Title = cleanSessionTitle(record.AITitle)
		case record.Type == "user" && !record.IsSidechain && prompt == "":
			prompt = claudePromptText(record.Message)
		}
		return session.Title == "" || session.CWD == ""
	})
	if session.Title == "" {
		session.Title = cleanSessionTitle(prompt)
	}
	if session.SessionID == "" || session.CWD == "" || session.Title == "" {
		return Session{}, false
	}
	return session, true
}

// claudePromptText pulls the words out of a user turn. Content arrives either
// as a bare string or as blocks, and only the text blocks are the user
// speaking: a tool result is recorded the same way and says nothing about what
// the conversation was for.
func claudePromptText(message json.RawMessage) string {
	if len(message) == 0 {
		return ""
	}
	var envelope struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(message, &envelope) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(envelope.Content, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(envelope.Content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, " ")
}

// --- codex ------------------------------------------------------------------

type codexRecord struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

func scanCodexSessions(query SessionQuery) []Session {
	root := filepath.Join(codexHome(), "sessions")
	files := collectHistoryFiles(root, func(name string) bool {
		return strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl")
	})
	return collectSessions(files, query, readCodexSession)
}

func readCodexSession(file historyFile, budget *scanBudget) (Session, bool) {
	session := Session{Image: "codex", UpdatedAt: file.modified}
	var fallback string
	forEachHeadLine(file.path, budget, func(line []byte) bool {
		var record codexRecord
		if json.Unmarshal(line, &record) != nil {
			return true
		}
		switch record.Type {
		case "session_meta":
			var meta struct {
				SessionID string    `json:"session_id"`
				ID        string    `json:"id"`
				CWD       string    `json:"cwd"`
				Timestamp time.Time `json:"timestamp"`
			}
			if json.Unmarshal(record.Payload, &meta) != nil {
				return true
			}
			session.SessionID = meta.SessionID
			if session.SessionID == "" {
				session.SessionID = meta.ID
			}
			if meta.CWD != "" {
				session.CWD = filepath.Clean(meta.CWD)
			}
			session.CreatedAt = meta.Timestamp.UTC()
		case "event_msg":
			var event struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			}
			if json.Unmarshal(record.Payload, &event) == nil && event.Type == "user_message" {
				session.Title = cleanSessionTitle(event.Message)
			}
		case "response_item":
			if fallback == "" {
				fallback = codexPromptText(record.Payload)
			}
		}
		return session.Title == ""
	})
	if session.Title == "" {
		session.Title = cleanSessionTitle(fallback)
	}
	if session.SessionID == "" || session.CWD == "" || session.Title == "" {
		return Session{}, false
	}
	return session, true
}

// codexPromptText is the standby for a rollout that carries no user_message
// event. The opening turns of a codex session are context the harness injects
// rather than anything the user typed, and each arrives as a single element
// wrapped in a tag, which is what excludes them here.
func codexPromptText(payload json.RawMessage) string {
	var item struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(payload, &item) != nil || item.Type != "message" || item.Role != "user" {
		return ""
	}
	var parts []string
	for _, block := range item.Content {
		text := strings.TrimSpace(block.Text)
		if block.Type != "input_text" || text == "" {
			continue
		}
		if strings.HasPrefix(text, "<") && strings.HasSuffix(text, ">") {
			continue
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, " ")
}
