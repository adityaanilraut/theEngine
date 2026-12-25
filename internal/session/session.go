// Package session persists conversations.
package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/automation"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// Usage holds cumulative API token and cost statistics persisted with a session.
type Usage struct {
	Unpriced         map[string]llm.TokenCounts `json:"unpriced,omitempty"`
	Steps            int                        `json:"steps,omitempty"`
	PromptTokens     int                        `json:"prompt_tokens,omitempty"`
	CachedTokens     int                        `json:"cached_tokens,omitempty"`
	CompletionTokens int                        `json:"completion_tokens,omitempty"`
	ReasoningTokens  int                        `json:"reasoning_tokens,omitempty"`
	Cost             float64                    `json:"cost,omitempty"`
	HasCost          bool                       `json:"has_cost,omitempty"`
}

// Session is a persisted conversation, stored as JSON in ~/.theengine/sessions.
// Metadata fields are declared before Messages so List can stream only the
// header without reading multi-megabyte transcripts.
type Session struct {
	ID           string               `json:"id"`
	Dir          string               `json:"dir"`
	Model        string               `json:"model"`
	Connection   string               `json:"connection,omitempty"`
	Endpoint     string               `json:"endpoint_fingerprint,omitempty"`
	Created      time.Time            `json:"created"`
	Updated      time.Time            `json:"updated"`
	Summary      string               `json:"title,omitempty"`
	Revision     uint64               `json:"revision,omitempty"`
	WorktreeBase string               `json:"worktree_base,omitempty"`
	ParentID     string               `json:"parent_id,omitempty"`
	Profile      string               `json:"profile,omitempty"`
	Restricted   bool                 `json:"restricted,omitempty"`
	Usage        Usage                `json:"usage,omitzero"`
	Messages     []llm.Message        `json:"messages"`
	Todos        []tools.TodoItem     `json:"todos,omitempty"`
	History      []llm.Message        `json:"history,omitempty"`
	Activities   []Activity           `json:"activities,omitempty"`
	Verification string               `json:"verification,omitempty"`
	Goal         automation.Goal      `json:"goal,omitzero"`
	Schedules    automation.Schedules `json:"schedules,omitempty"`
	PlanMode     bool                 `json:"plan_mode,omitempty"`
	Plan         string               `json:"plan,omitempty"`
	LastOutcome  string               `json:"last_outcome,omitempty"`
	Recovered    []Activity           `json:"-"`

	mu          sync.Mutex
	lock        *os.File
	loaded      bool
	journalSize int64
	journalErr  error
	pending     map[string]Activity
}

func New(dir, model string) *Session {
	b := make([]byte, 3)
	rand.Read(b)
	now := time.Now()
	return &Session{ID: now.Format("20060102-150405-") + hex.EncodeToString(b), Dir: dir, Model: model, Created: now}
}

func dir() string { return filepath.Join(config.HomeDir(), "sessions") }

func path(id string) string { return filepath.Join(dir(), id+".json") }

func validID(id string) bool {
	return id != "" && id != "." && id != ".." && filepath.Base(id) == id && !strings.ContainsAny(id, `/\`)
}

func (s *Session) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		if err := s.acquire(); err != nil {
			return err
		}
		defer s.release()
	}
	return s.save()
}

func (s *Session) save() error {
	if s.journalErr != nil {
		return s.journalErr
	}
	if len(s.pending) != 0 {
		return fmt.Errorf("session %s: cannot checkpoint while mutations are pending", s.ID)
	}
	if s.Summary == "" {
		s.Summary = s.firstUserTitle()
	}
	s.Updated = time.Now()
	s.Revision++
	committed := false
	defer func() {
		if !committed {
			s.Revision--
		}
	}()
	// Until compaction the transcript is generally identical to the model
	// context. Avoid duplicating it, including any base64 attachments.
	history := s.History
	if reflect.DeepEqual(history, s.Messages) {
		history = nil
	}
	data, err := json.Marshal(struct {
		*Session
		History []llm.Message `json:"history,omitempty"`
	}{s, history})
	if err != nil {
		return err
	}
	p := path(s.ID)
	d := filepath.Dir(p)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	if err := tools.WriteFileAtomic(p, data, 0o600, true); err != nil {
		return err
	}
	committed, s.loaded = true, true
	// An interrupted cleanup is harmless. Replay ignores older revisions.
	if err := syncDir(d); err != nil {
		return err
	}
	if s.journalSize != 0 {
		if err := os.Remove(journalPath(s.ID)); err != nil && !os.IsNotExist(err) {
			return err
		}
		s.journalSize = 0
	}
	return nil
}

func Load(id string) (*Session, error) {
	if !validID(id) {
		return nil, fmt.Errorf("invalid session id %q", id)
	}
	data, err := os.ReadFile(path(id))
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("session %s: %w", id, err)
	}
	if s.ID == "" {
		s.ID = id
	}
	if s.ID != id {
		return nil, fmt.Errorf("session %s: invalid id %q", id, s.ID)
	}
	s.loaded = true
	if s.History == nil {
		s.History = slices.Clone(s.Messages)
	}
	if err := s.replay(); err != nil {
		return nil, fmt.Errorf("session %s: %w", id, err)
	}
	return &s, nil
}

// LoadInDir opens a session only in its original working directory.
func LoadInDir(id, workDir string) (*Session, error) {
	if workDir == "" {
		return nil, fmt.Errorf("cannot resume session %q without a working directory", id)
	}
	s, err := Load(id)
	if err != nil {
		return nil, err
	}
	if s.ParentID != "" {
		return nil, fmt.Errorf("resume this child through parent session %s", s.ParentID)
	}
	if s.Dir == "" {
		// Older sessions without a recorded directory take on the current one.
		s.Dir = workDir
	}
	if filepath.Clean(s.Dir) == filepath.Clean(workDir) {
		return s, nil
	}
	original, originalErr := os.Stat(s.Dir)
	current, currentErr := os.Stat(workDir)
	if originalErr == nil && currentErr == nil && os.SameFile(original, current) {
		return s, nil
	}
	return nil, fmt.Errorf("session %q belongs to %q. Resume it from that directory", id, s.Dir)
}

// List returns metadata for sessions started in workDir (all if empty), newest
// first. Messages are omitted for speed; call Load(s.ID) to resume a session.
func List(workDir string) []*Session {
	return listSessions(workDir, "")
}

// Children lists resumable agent IDs belonging to this parent session.
func (s *Session) Children() []*Session {
	return listSessions(s.Dir, s.ID)
}

// Descendants collects nested usage without rescanning the session directory
// for each generation. An invalid cycle cannot duplicate a session's bill.
func (s *Session) Descendants() []*Session {
	children := map[string][]*Session{}
	paths, _ := filepath.Glob(filepath.Join(dir(), "*.json"))
	for _, p := range paths {
		child, err := loadMeta(strings.TrimSuffix(filepath.Base(p), ".json"))
		if err == nil && child.Dir == s.Dir && child.ParentID != "" {
			children[child.ParentID] = append(children[child.ParentID], child)
		}
	}
	queue := []*Session{s}
	seen := map[string]bool{s.ID: true}
	for i := 0; i < len(queue); i++ {
		for _, child := range children[queue[i].ID] {
			if !seen[child.ID] {
				seen[child.ID] = true
				queue = append(queue, child)
			}
		}
	}
	return queue[1:]
}

func listSessions(workDir, parentID string) []*Session {
	paths, _ := filepath.Glob(filepath.Join(dir(), "*.json"))
	var list []*Session
	for _, p := range paths {
		s, err := loadMeta(strings.TrimSuffix(filepath.Base(p), ".json"))
		if err == nil && s.ParentID == parentID && (workDir == "" || s.Dir == workDir) {
			list = append(list, s)
		}
	}
	slices.SortFunc(list, func(a, b *Session) int { return b.Updated.Compare(a.Updated) })
	return list
}

func loadMeta(id string) (*Session, error) {
	if !validID(id) {
		return nil, fmt.Errorf("invalid session id %q", id)
	}
	f, err := os.Open(path(id))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("session %s: %w", id, err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("session %s: expected JSON object", id)
	}

	var s Session
	hasTitle := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("session %s: %w", id, err)
		}
		key, ok := kt.(string)
		if !ok {
			return nil, fmt.Errorf("session %s: invalid key", id)
		}
		switch key {
		case "id":
			err = dec.Decode(&s.ID)
		case "dir":
			err = dec.Decode(&s.Dir)
		case "model":
			err = dec.Decode(&s.Model)
		case "usage":
			err = dec.Decode(&s.Usage)
		case "created":
			err = dec.Decode(&s.Created)
		case "updated":
			err = dec.Decode(&s.Updated)
		case "revision":
			err = dec.Decode(&s.Revision)
		case "profile":
			err = dec.Decode(&s.Profile)
		case "worktree_base":
			err = dec.Decode(&s.WorktreeBase)
		case "parent_id":
			err = dec.Decode(&s.ParentID)
		case "title":
			err = dec.Decode(&s.Summary)
			hasTitle = true
		case "messages":
			if hasTitle || s.Revision != 0 {
				goto done
			}
			err = dec.Decode(&s.Messages)
		default:
			var skip json.RawMessage
			err = dec.Decode(&skip)
		}
		if err != nil {
			return nil, fmt.Errorf("session %s: %w", id, err)
		}
	}
done:
	if s.ID == "" {
		s.ID = id
	}
	if s.ID != id {
		return nil, fmt.Errorf("session %s: invalid id %q", id, s.ID)
	}
	if s.Summary == "" {
		s.Summary = s.firstUserTitle()
	}
	s.Messages = nil
	return &s, nil
}

func (s *Session) firstUserTitle() string {
	for _, m := range s.Messages {
		if m.Role == "user" {
			return textutil.OneLine(m.Content, 70)
		}
	}
	return ""
}

func (s *Session) Title() string {
	if s.Summary != "" {
		return s.Summary
	}
	if t := s.firstUserTitle(); t != "" {
		return t
	}
	return "(empty)"
}
