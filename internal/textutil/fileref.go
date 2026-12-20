package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// FileReference is an @path or @"quoted path" token in a prompt.
type FileReference struct {
	Path       string
	Start, End int // byte offsets into the original prompt
	Quoted     bool
	Closed     bool
}

// FileReferences includes unfinished references so the composer can complete
// them. The sender only expands closed references.
func FileReferences(input string) []FileReference {
	var refs []FileReference
	atStart := true
	for i := 0; i < len(input); {
		if atStart && input[i] == '@' {
			ref := readFileReference(input, i)
			refs = append(refs, ref)
			i, atStart = ref.End, false
			continue
		}
		r, size := utf8.DecodeRuneInString(input[i:])
		i += size
		atStart = unicode.IsSpace(r)
	}
	return refs
}

func readFileReference(input string, start int) FileReference {
	i := start + 1
	ref := FileReference{Start: start, Closed: true}
	if i == len(input) || input[i] != '"' {
		end := strings.IndexFunc(input[i:], unicode.IsSpace)
		if end < 0 {
			end = len(input) - i
		}
		ref.Path, ref.End = input[i:i+end], i+end
		return ref
	}
	ref.Quoted, ref.Closed = true, false
	i++
	var path strings.Builder
	for i < len(input) {
		c := input[i]
		i++
		if c == '"' {
			ref.Closed = true
			break
		}
		if c == '\\' && i < len(input) && (input[i] == '"' || input[i] == '\\') {
			c = input[i]
			i++
		}
		path.WriteByte(c)
	}
	ref.Path, ref.End = path.String(), i
	return ref
}

func FormatFileReference(path string) string {
	if !strings.ContainsRune(path, '"') && strings.IndexFunc(path, unicode.IsSpace) < 0 {
		return "@" + path
	}
	return `@"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
}
