package tools

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

type pathLock struct {
	mu   sync.Mutex
	refs int
}

var (
	fileLocksMu sync.Mutex
	fileLocks   = map[string]*pathLock{}
)

// lockPath serializes write/edit operations targeting the same file path so
// parallel tool calls in one response cannot clobber each other's changes.
func lockPath(p string) func() {
	key := filepath.Clean(p)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	fileLocksMu.Lock()
	pl := fileLocks[key]
	if pl == nil {
		pl = &pathLock{}
		fileLocks[key] = pl
	}
	pl.refs++
	fileLocksMu.Unlock()

	pl.mu.Lock()
	return func() {
		pl.mu.Unlock()
		fileLocksMu.Lock()
		pl.refs--
		if pl.refs == 0 {
			delete(fileLocks, key)
		}
		fileLocksMu.Unlock()
	}
}

const (
	readMaxBytes    = MaxOutput - 500
	maxEditFileSize = 10 << 20
)

func readFile(directoryHint string) *Tool {
	return &Tool{
		Name:        "read_file",
		Description: "Read a text or image file. Text lines are numbered; use offset/limit for large files.",
		Params: Object([]string{"path"}, map[string]any{
			"path":   Param("string", "File path"),
			"offset": Param("integer", "1-based start line"),
			"limit":  Param("integer", "Max lines (default 2000)"),
		}),
		MainArgKey: "path",
		ReadOnly:   true,
		Run: Typed(func(ctx context.Context, in struct {
			Path          string
			Offset, Limit int
		}) (string, error) {
			if in.Path == "" {
				return "", errors.New("path is required")
			}
			info, err := os.Stat(in.Path)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return "", fmt.Errorf("%s is a directory; %s", in.Path, directoryHint)
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("%s is not a regular file", in.Path)
			}
			f, err := os.Open(in.Path)
			if err != nil {
				return "", err
			}
			defer f.Close()
			r := bufio.NewReaderSize(f, 32<<10)
			probe, err := r.Peek(8000)
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
				return "", err
			}
			if len(probe) == 0 {
				return "(empty file)", nil
			}
			if mimeType, ok := DetectImageMIME(probe); ok {
				if info.Size() > MaxImageBytes {
					return "", fmt.Errorf("image file too large (%d bytes, max %d bytes)", info.Size(), MaxImageBytes)
				}
				data, err := io.ReadAll(io.LimitReader(r, MaxImageBytes+1))
				if err != nil {
					return "", err
				}
				if len(data) > MaxImageBytes {
					return "", fmt.Errorf("image file too large (max %d bytes)", MaxImageBytes)
				}
				return attachImage(ctx, "Read image "+in.Path, in.Path, mimeType, data), nil
			}
			if isBinary(probe) {
				return "", errors.New("binary file")
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 2000
			}
			start := max(in.Offset, 1)
			end := start + limit
			var b strings.Builder
			lineNum := 0
			byteLimited := false
			nextOffset := start
			for lineNum+1 < end {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				line, ok, err := readClippedLine(r, 2004)
				if err != nil {
					return "", err
				}
				if !ok {
					break
				}
				lineNum++
				if lineNum >= start {
					formatted := fmt.Sprintf("%6d\t%s\n", lineNum, textutil.Clip(line, 2000))
					if b.Len() > 0 && b.Len()+len(formatted) > readMaxBytes {
						byteLimited = true
						nextOffset = lineNum
						break
					}
					b.WriteString(formatted)
					nextOffset = lineNum + 1
				}
			}
			if lineNum < start {
				return fmt.Sprintf("offset beyond end of file (%d lines)", lineNum), nil
			}
			hasMore := byteLimited
			if !hasMore {
				_, err := r.Peek(1)
				if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
					return "", err
				}
				hasMore = err == nil || errors.Is(err, bufio.ErrBufferFull)
			}
			if hasMore {
				reason := ""
				if byteLimited {
					reason = "output size limit reached; "
				}
				fmt.Fprintf(&b, "... more lines (%suse offset=%d to continue)\n", reason, nextOffset)
			}
			return b.String(), nil
		}),
	}
}

func readClippedLine(r *bufio.Reader, maxBytes int) (string, bool, error) {
	var b []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(b) < maxBytes {
			need := maxBytes - len(b)
			b = append(b, frag[:min(len(frag), need)]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return strings.TrimRight(string(b), "\r\n"), len(b) > 0, nil
			}
			return "", false, err
		}
		return strings.TrimRight(string(b), "\r\n"), true, nil
	}
}

// WriteFileAtomic writes data to a temporary file in the target's directory and
// renames it into place, preserving existing file permissions and symlink targets.
// When syncData is true, the temporary file is fsynced before renaming.
func WriteFileAtomic(path string, data []byte, defaultPerm os.FileMode, syncData bool) error {
	target := path
	if lfi, err := os.Lstat(path); err == nil && lfi.Mode()&os.ModeSymlink != 0 {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			target = resolved
		}
	}
	perm := defaultPerm
	if fi, err := os.Stat(target); err == nil {
		if fi.IsDir() {
			return fmt.Errorf("%s is a directory", path)
		}
		perm = fi.Mode().Perm()
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".theengine-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if syncData {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, target)
}

func writeFile() *Tool {
	return checkedFileTool(&Tool{
		Name:        "write_file",
		Description: "Create or overwrite a file atomically.",
		Params: Object([]string{"path", "content"}, map[string]any{
			"path":    Param("string", "File path"),
			"content": Param("string", "Full file content"),
		}),
		MainArgKey: "path",
		Run:        fileRunner(false),
	})
}

type editOp struct {
	Old string `json:"old_string"`
	New string `json:"new_string"`
	All bool   `json:"replace_all"`
}

// Validate before decoding into editOp, where a missing replacement and an
// intentional deletion would otherwise both be represented by an empty string.
func validateEdit(args map[string]any) error {
	if edits, multi := args["edits"]; multi {
		list, _ := edits.([]any)
		if len(list) == 0 {
			return errors.New("edits must be a non-empty array")
		}
		for _, key := range []string{"old_string", "new_string", "replace_all"} {
			if _, mixed := args[key]; mixed {
				return errors.New("cannot combine edits with old_string/new_string/replace_all")
			}
		}
		for i, item := range list {
			op, _ := item.(map[string]any)
			if err := validateEditStrings(op); err != nil {
				return fmt.Errorf("edit %d: %w", i+1, err)
			}
		}
		return nil
	}
	return validateEditStrings(args)
}

func validateEditStrings(op map[string]any) error {
	old, _ := op["old_string"].(string)
	if old == "" {
		return errors.New("old_string is required")
	}
	replacement, ok := op["new_string"].(string)
	if !ok {
		return errors.New("new_string is required")
	}
	if old == replacement {
		return errors.New("old_string and new_string are identical")
	}
	return nil
}

func editFile() *Tool {
	return checkedFileTool(&Tool{
		Name:        "edit_file",
		Description: "Replace exact text in a file atomically. Use old_string/new_string for one edit, or edits: [{old_string, new_string}] to batch multiple disjoint edits in one call. Each old_string must match once unless replace_all is true.",
		Params: Object([]string{"path"}, map[string]any{
			"path":        Param("string", "File path"),
			"old_string":  Param("string", "Exact text to replace (single edit)"),
			"new_string":  Param("string", "Replacement text (single edit)"),
			"replace_all": Param("boolean", "Replace all occurrences"),
			"edits": map[string]any{
				"type":        "array",
				"description": "Batch of sequential edits applied atomically (do not combine with old_string/new_string)",
				"items": Object([]string{"old_string", "new_string"}, map[string]any{
					"old_string":  Param("string", "Exact text to replace"),
					"new_string":  Param("string", "Replacement text"),
					"replace_all": Param("boolean", "Replace all occurrences"),
				}),
			},
		}),
		MainArgKey: "path",
		Run:        fileRunner(true),
	})
}

type editInput struct {
	Path  string
	Old   string   `json:"old_string"`
	New   string   `json:"new_string"`
	All   bool     `json:"replace_all"`
	Edits []editOp `json:"edits"`
}

func (in editInput) apply(original string) (string, string, error) {
	var ops []editOp
	if len(in.Edits) > 0 {
		ops = in.Edits
	} else {
		ops = []editOp{{Old: in.Old, New: in.New, All: in.All}}
	}
	content := original
	hasCRLF := strings.Contains(content, "\r\n")
	totalReplacements := 0
	firstLine := 0
	for i, op := range ops {
		prefix := ""
		if len(in.Edits) > 0 {
			prefix = fmt.Sprintf("edit %d: ", i+1)
		}
		oldStr, newStr := op.Old, op.New
		n := strings.Count(content, oldStr)
		if n == 0 && hasCRLF && !strings.Contains(oldStr, "\r") && strings.Contains(oldStr, "\n") {
			crlfOld := strings.ReplaceAll(oldStr, "\n", "\r\n")
			if cn := strings.Count(content, crlfOld); cn > 0 {
				oldStr = crlfOld
				newStr = strings.ReplaceAll(newStr, "\n", "\r\n")
				n = cn
			}
		}
		if n == 0 {
			return "", "", errors.New(prefix + "old_string not found in file" + editHint(content, oldStr, false))
		}
		if n > 1 && !op.All {
			return "", "", fmt.Errorf("%sold_string matches %d times%s; add surrounding context or set replace_all", prefix, n, editHint(content, oldStr, true))
		}
		if !op.All {
			n = 1
		}
		if i == 0 {
			if idx := strings.Index(content, oldStr); idx >= 0 {
				firstLine = strings.Count(content[:idx], "\n") + 1
			}
		}
		content = strings.Replace(content, oldStr, newStr, n)
		totalReplacements += n
	}
	if len(in.Edits) > 0 {
		return content, fmt.Sprintf("edited %s (%d edits, %d replacement(s))", in.Path, len(ops), totalReplacements), nil
	}
	if firstLine > 0 && totalReplacements == 1 {
		return content, fmt.Sprintf("edited %s (1 replacement(s) at line %d)", in.Path, firstLine), nil
	}
	return content, fmt.Sprintf("edited %s (%d replacement(s))", in.Path, totalReplacements), nil
}

// Staging can precede user approval. Return locations, never file contents,
// and never apply an approximate match.
func editHint(content, old string, exact bool) string {
	var lines []int
	if exact {
		line := 1
		for len(lines) < 3 && old != "" {
			before, after, ok := strings.Cut(content, old)
			if !ok {
				break
			}
			line += strings.Count(before, "\n")
			lines = append(lines, line)
			line += strings.Count(old, "\n")
			content = after
		}
		return fmt.Sprintf(" at lines %v", lines)
	}
	// Use the longest meaningful line as an anchor, ignoring indentation.
	anchor := ""
	for line := range strings.SplitSeq(old, "\n") {
		if line = strings.TrimSpace(line); len(line) > len(anchor) {
			anchor = line
		}
	}
	if len(anchor) >= 4 {
		lineNo := 0
		for line := range strings.SplitSeq(content, "\n") {
			lineNo++
			if strings.Contains(line, anchor) {
				lines = append(lines, lineNo)
				if len(lines) == 3 {
					break
				}
			}
		}
	}
	if len(lines) > 0 {
		return fmt.Sprintf(". Read around lines %v and copy exact spacing", lines)
	}
	return ". Search for a shorter distinctive fragment, then read the surrounding lines"
}

// compactDiffLines produces a concise unified-style preview of changes between
// before and after, bounded to maxLines entries.
func compactDiffLines(before, after string, maxLines int) []string {
	if before == after || maxLines <= 0 {
		return nil
	}
	oldLines, newLines, prefix, oldEnd, newEnd := diffBounds(before, after)
	var out []string
	ctxStart := max(prefix-1, 0)
	for i := ctxStart; i < prefix; i++ {
		out = append(out, "  "+oldLines[i])
	}
	for i := prefix; i < oldEnd; i++ {
		out = append(out, "- "+oldLines[i])
	}
	for i := prefix; i < newEnd; i++ {
		out = append(out, "+ "+newLines[i])
	}
	ctxEnd := min(oldEnd+1, len(oldLines))
	for i := oldEnd; i < ctxEnd; i++ {
		out = append(out, "  "+oldLines[i])
	}
	if len(out) > maxLines {
		extra := len(out) - maxLines
		out = append(out[:maxLines], fmt.Sprintf("... (+%d more lines)", extra))
	}
	return out
}

func diffBounds(before, after string) (oldLines, newLines []string, prefix, oldEnd, newEnd int) {
	if before != "" {
		oldLines = strings.Split(strings.ReplaceAll(before, "\r\n", "\n"), "\n")
	}
	if after != "" {
		newLines = strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n")
	}
	if before == "" || after == "" {
		if strings.HasSuffix(before, "\n") {
			oldLines = oldLines[:len(oldLines)-1]
		}
		if strings.HasSuffix(after, "\n") {
			newLines = newLines[:len(newLines)-1]
		}
	}
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd, newEnd = len(oldLines), len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	return
}

func listDir() *Tool {
	return &Tool{
		Name:        "list_dir",
		Description: "List a directory. Directories end with /.",
		Params:      Object(nil, map[string]any{"path": Param("string", "Directory (default: current directory)")}),
		MainArgKey:  "path",
		ReadOnly:    true,
		Run: Typed(func(ctx context.Context, in struct{ Path string }) (string, error) {
			dir := cmp.Or(in.Path, ".")
			entries, err := os.ReadDir(dir)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			blocked := ignorePaths(protect.From(ctx).Root)
			for i, e := range entries {
				if protect.Sensitive(e.Name()) || blocked(filepath.Join(dir, e.Name()), e.IsDir()) {
					continue
				}
				if i == 1000 {
					fmt.Fprintf(&b, "... %d more entries\n", len(entries)-i)
					break
				}
				b.WriteString(e.Name())
				isDir := e.IsDir()
				if !isDir && e.Type()&os.ModeSymlink != 0 {
					if fi, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && fi.IsDir() {
						isDir = true
					}
				}
				if isDir {
					b.WriteString("/")
				}
				b.WriteString("\n")
			}
			return cmp.Or(b.String(), "(empty directory)"), nil
		}),
	}
}
