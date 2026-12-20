package tui

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

func loadHistory(path string) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var entries []string
	r := bufio.NewReader(f)
	for {
		// A pasted prompt can exceed the scanner token limit.
		line, err := r.ReadBytes('\n')
		var entry string
		if json.Unmarshal(line, &entry) == nil && strings.TrimSpace(entry) != "" {
			entries = append(entries, entry)
			if len(entries) > maxHistory {
				entries[0] = ""
				entries = entries[1:]
			}
		}
		if err != nil {
			break
		}
	}
	return entries
}

func saveHistory(path string, entries []string) {
	if path == "" {
		return
	}
	if len(entries) > maxHistory {
		entries = entries[len(entries)-maxHistory:]
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, entry := range entries {
		if strings.TrimSpace(entry) != "" {
			_ = enc.Encode(entry)
		}
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = tools.WriteFileAtomic(path, buf.Bytes(), 0o600, false)
}
