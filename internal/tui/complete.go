package tui

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/adityaanilraut/theEngine/internal/textutil"
)

type completion struct {
	start, end int
	choices    []string
	selected   int
	offset     int
}

// complete finds replacements for the token at the editor's cursor.
func complete(input string, cursor int, commands []string) completion {
	prefix := input[:cursor]
	if strings.HasPrefix(prefix, "/") && strings.IndexFunc(prefix, unicode.IsSpace) < 0 {
		end := strings.IndexFunc(input, unicode.IsSpace)
		if end < 0 {
			end = len(input)
		}
		result := completion{end: end}
		for _, cmd := range commands {
			if strings.HasPrefix(cmd, prefix) {
				result.choices = append(result.choices, cmd+" ")
			}
		}
		return result
	}
	return fileCompletion(input, cursor, 0)
}

func fileCompletion(input string, cursor, minLen int) completion {
	prefix := input[:cursor]
	for _, ref := range textutil.FileReferences(prefix) {
		if ref.End != cursor || len(ref.Path) < minLen {
			continue
		}
		end := ref.End
		for _, full := range textutil.FileReferences(input) {
			if full.Start == ref.Start {
				end = full.End
				break
			}
		}
		return completion{start: ref.Start, end: end, choices: completePath(ref.Path)}
	}
	return completion{}
}

func completePath(prefix string) []string {
	dir, base := filepath.Split(prefix)
	readDir := dir
	if readDir == "" {
		readDir = "."
	}
	entries, err := os.ReadDir(readDir)
	if err != nil {
		return nil
	}
	var choices []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base) || (strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".")) {
			continue
		}
		if entry.IsDir() {
			name += string(filepath.Separator)
		}
		choices = append(choices, textutil.FormatFileReference(dir+name))
	}
	return choices
}
