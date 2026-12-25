package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/filelock"
	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// Only explicit user commands write notes. They live outside the repository
// and are independent of session compaction, undo and chat rewind.
type projectMemory struct {
	path  string
	notes []string
}

const memoryLimit = 4096

func memoryPath(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	name := fmt.Sprintf("%x.txt", sha256.Sum256([]byte(filepath.Clean(dir))))
	return filepath.Join(config.HomeDir(), "memory", name)
}

func (m *projectMemory) load() error {
	f, err := os.Open(m.path)
	if os.IsNotExist(err) {
		m.notes = nil
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, memoryLimit+1))
	if err != nil {
		return err
	}
	if len(raw) > memoryLimit || !utf8.Valid(raw) {
		return errors.New("invalid or oversized project memory")
	}
	var notes []string
	for line := range strings.Lines(string(raw)) {
		if note := strings.TrimSpace(line); note != "" {
			if err := validNote(note); err != nil {
				return err
			}
			notes = append(notes, note)
		}
	}
	m.notes = notes
	return nil
}

func validNote(s string) error {
	if s == "" || !utf8.ValidString(s) || len(s) > 512 || strings.ContainsAny(s, "\r\n") || textutil.TerminalText(s) != s {
		return errors.New("use one line of text up to 512 bytes")
	}
	if protect.Redact(s) != s {
		return errors.New("remove possible credentials before saving a note")
	}
	return nil
}

func (m *projectMemory) command(arg string) error {
	if arg == "" || arg == "list" {
		return m.load()
	}
	action, value, _ := strings.Cut(arg, " ")
	value = strings.TrimSpace(value)
	if err := os.MkdirAll(filepath.Dir(m.path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(m.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := filelock.Try(lock); err != nil {
		return err
	}
	next := projectMemory{path: m.path}
	if err := next.load(); err != nil {
		return err
	}
	switch action {
	case "add":
		if err := validNote(value); err != nil {
			return err
		}
		if !slices.Contains(next.notes, value) {
			next.notes = append(next.notes, value)
		}
	case "remove":
		if !slices.Equal(next.notes, m.notes) {
			return errors.New("notes changed in another session. Run /memory before removing a note")
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > len(next.notes) {
			return errors.New("choose a note number from /memory")
		}
		next.notes = slices.Delete(next.notes, n-1, n)
	default:
		return errors.New("usage: /memory [add NOTE|remove NUMBER]")
	}
	data := strings.Join(next.notes, "\n")
	if len(data) > memoryLimit {
		return errors.New("project memory is full (4096 bytes). Remove an old note first")
	}
	if err := tools.WriteFileAtomic(m.path, []byte(data), 0600, true); err != nil {
		return err
	}
	*m = next
	return nil
}

func (m projectMemory) prompt() string {
	if len(m.notes) == 0 {
		return ""
	}
	return "\n# User-saved project notes\n" + strings.Join(m.notes, "\n") + "\n"
}

func (m projectMemory) display() string {
	if len(m.notes) == 0 {
		return "No project notes. Use /memory add NOTE to include a note in future prompts for this directory."
	}
	var b strings.Builder
	b.WriteString("Project notes shared with models in this directory")
	for i, note := range m.notes {
		fmt.Fprintf(&b, "\n%d. %s", i+1, note)
	}
	return b.String()
}
