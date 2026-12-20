package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/adityaanilraut/theEngine/internal/textutil"
)

const maxGlobResults = 1000

func globTool() *Tool {
	return &Tool{
		Name:        "glob",
		Description: "Find files by glob pattern, e.g. **/*.go, src/**/*.{ts,tsx}. A pattern without / matches file names at any depth. Respects .gitignore and skips .git and node_modules unless no_ignore is true.",
		Params: Object([]string{"pattern"}, map[string]any{
			"pattern":   Param("string", "Glob pattern"),
			"path":      Param("string", "Directory to search (default: current directory)"),
			"exclude":   Param("string", "Exclude files matching this glob pattern"),
			"no_ignore": Param("boolean", "Include files ignored by .gitignore and default skip directories (still skips .git)"),
		}),
		MainArgKey: "pattern",
		ReadOnly:   true,
		Run: Typed(func(ctx context.Context, in struct {
			Pattern  string
			Path     string
			Exclude  string
			NoIgnore bool `json:"no_ignore"`
		}) (string, error) {
			if in.Pattern == "" {
				return "", errors.New("pattern is required")
			}
			re, err := globRegexp(in.Pattern)
			if err != nil {
				return "", err
			}
			var exclude *regexp.Regexp
			if in.Exclude != "" {
				if exclude, err = globRegexp(in.Exclude); err != nil {
					return "", err
				}
			}
			var out []string
			truncated := false
			err = walkFiles(ctx, cmp.Or(in.Path, "."), in.NoIgnore, func(p, rel string) bool {
				if exclude != nil && globMatch(exclude, in.Exclude, p, rel) {
					return true
				}
				if globMatch(re, in.Pattern, p, rel) {
					if len(out) >= maxGlobResults {
						truncated = true
						return false
					}
					out = append(out, p)
				}
				return true
			})
			if err != nil {
				return "", err
			}
			slices.Sort(out)
			if truncated {
				out = append(out, fmt.Sprintf("(stopped after %d files; narrow the pattern)", maxGlobResults))
			}
			return cmp.Or(strings.Join(out, "\n"), "no files found"), nil
		}),
	}
}

func grepTool() *Tool {
	return &Tool{
		Name:        "grep",
		Description: "Search file contents with a regular expression (Go RE2 syntax) or literal string. Respects .gitignore and skips binary files, .git and node_modules unless no_ignore is true.",
		Params: Object([]string{"pattern"}, map[string]any{
			"pattern":       Param("string", "Regular expression (or literal text when fixed_strings is true)"),
			"path":          Param("string", "File or directory to search (default: current directory)"),
			"glob":          Param("string", "Only search files matching this glob, e.g. *.go"),
			"exclude":       Param("string", "Exclude files matching this glob"),
			"ignore_case":   Param("boolean", "Case-insensitive search"),
			"fixed_strings": Param("boolean", "Treat pattern as a literal string instead of a regex"),
			"context":       Param("integer", "Number of context lines before and after each match (max 20)"),
			"before":        Param("integer", "Number of context lines before each match (max 20; overrides context)"),
			"after":         Param("integer", "Number of context lines after each match (max 20; overrides context)"),
			"output_mode": map[string]any{
				"type":        "string",
				"enum":        []string{"content", "files_with_matches", "count"},
				"description": "Output format: content (default, path:line:text), files_with_matches (file paths only), or count (path:count)",
			},
			"no_ignore": Param("boolean", "Include files ignored by .gitignore and default skip directories (still skips .git)"),
			"limit":     Param("integer", "Maximum matches or files (default 200)"),
		}),
		MainArgKey: "pattern",
		ReadOnly:   true,
		Run: Typed(func(ctx context.Context, in struct {
			Pattern, Path, Glob, Exclude string
			IgnoreCase                   bool `json:"ignore_case"`
			FixedStrings                 bool `json:"fixed_strings"`
			Context, Before, After       int
			OutputMode                   string `json:"output_mode"`
			NoIgnore                     bool   `json:"no_ignore"`
			Limit                        int
		}) (string, error) {
			if in.Pattern == "" {
				return "", errors.New("pattern is required")
			}
			mode := cmp.Or(in.OutputMode, "content")
			switch mode {
			case "content", "files_with_matches", "count":
			default:
				return "", fmt.Errorf("invalid output_mode %q (must be content, files_with_matches or count)", mode)
			}
			expr := in.Pattern
			if in.FixedStrings {
				expr = regexp.QuoteMeta(expr)
			}
			if in.IgnoreCase {
				expr = "(?i)" + expr
			}
			re, err := regexp.Compile(expr)
			if err != nil {
				return "", err
			}
			var include, exclude *regexp.Regexp
			if in.Glob != "" {
				if include, err = globRegexp(in.Glob); err != nil {
					return "", err
				}
			}
			if in.Exclude != "" {
				if exclude, err = globRegexp(in.Exclude); err != nil {
					return "", err
				}
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 200
			}
			beforeCtx := clampContext(in.Context)
			afterCtx := clampContext(in.Context)
			if in.Before > 0 {
				beforeCtx = clampContext(in.Before)
			}
			if in.After > 0 {
				afterCtx = clampContext(in.After)
			}
			hasCtx := mode == "content" && (beforeCtx > 0 || afterCtx > 0)

			const maxGrepFileSize = 10 << 20
			var out []string
			matches := 0
			truncated := false
			err = walkFiles(ctx, cmp.Or(in.Path, "."), in.NoIgnore, func(p, rel string) bool {
				if include != nil && !globMatch(include, in.Glob, p, rel) {
					return true
				}
				if exclude != nil && globMatch(exclude, in.Exclude, p, rel) {
					return true
				}
				if fi, err := os.Stat(p); err != nil || fi.Size() == 0 || fi.Size() > maxGrepFileSize {
					return true
				}
				f, err := os.Open(p)
				if err != nil {
					return true
				}
				defer f.Close()
				r := bufio.NewReaderSize(f, 32<<10)
				probe, err := r.Peek(8000)
				if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
					return true
				}
				if len(probe) == 0 || isBinary(probe) {
					return true
				}
				sc := bufio.NewScanner(r)
				sc.Buffer(make([]byte, 64<<10), maxGrepFileSize+1)

				switch mode {
				case "files_with_matches":
					for sc.Scan() {
						if ctx.Err() != nil {
							return false
						}
						if re.Match(sc.Bytes()) {
							if matches >= limit {
								truncated = true
								return false
							}
							out = append(out, p)
							matches++
							return true
						}
					}
					return sc.Err() == nil || ctx.Err() == nil

				case "count":
					fileCount := 0
					for sc.Scan() {
						if ctx.Err() != nil {
							return false
						}
						if re.Match(sc.Bytes()) {
							fileCount++
						}
					}
					if fileCount > 0 {
						if matches >= limit {
							truncated = true
							return false
						}
						out = append(out, fmt.Sprintf("%s:%d", p, fileCount))
						matches++
					}
					return true

				default: // "content"
					type ctxLine struct {
						num  int
						text string
					}
					var prev []ctxLine
					lastEmitted := 0
					hasFileOut := false
					afterRem := 0
					for lineNum := 1; sc.Scan(); lineNum++ {
						if ctx.Err() != nil {
							return false
						}
						line := sc.Bytes()
						if re.Match(line) {
							if matches >= limit {
								truncated = true
								return false
							}
							if hasCtx {
								firstNum := lineNum
								if len(prev) > 0 {
									firstNum = prev[0].num
								}
								if hasFileOut && firstNum > lastEmitted+1 {
									out = append(out, "--")
								}
								for _, pl := range prev {
									out = append(out, fmt.Sprintf("%s-%d-%s", p, pl.num, pl.text))
									lastEmitted = pl.num
								}
								prev = prev[:0]
							}
							out = append(out, fmt.Sprintf("%s:%d:%s", p, lineNum, textutil.Clip(string(line), 300)))
							lastEmitted = lineNum
							hasFileOut = true
							afterRem = afterCtx
							matches++
						} else if hasCtx {
							clipped := textutil.Clip(string(line), 300)
							if afterRem > 0 {
								out = append(out, fmt.Sprintf("%s-%d-%s", p, lineNum, clipped))
								lastEmitted = lineNum
								afterRem--
							} else if beforeCtx > 0 {
								if len(prev) == beforeCtx {
									copy(prev, prev[1:])
									prev[len(prev)-1] = ctxLine{num: lineNum, text: clipped}
								} else {
									prev = append(prev, ctxLine{num: lineNum, text: clipped})
								}
							}
						}
					}
					return true
				}
			})
			if err != nil {
				return "", err
			}
			if truncated {
				unit := "matches"
				if mode != "content" {
					unit = "files"
				}
				out = append(out, fmt.Sprintf("(stopped after %d %s)", limit, unit))
			}
			return cmp.Or(strings.Join(out, "\n"), "no matches"), nil
		}),
	}
}

func clampContext(n int) int {
	if n <= 0 {
		return 0
	}
	return min(n, 20)
}

var (
	vcsDirs  = map[string]bool{".git": true, ".hg": true, ".svn": true}
	skipDirs = map[string]bool{".git": true, ".hg": true, ".svn": true, "node_modules": true, "__pycache__": true, ".venv": true}
)

// walkFiles calls fn for every regular file under root until fn returns false.
// When noIgnore is false, it skips default skipDirs and honors .gitignore files.
func walkFiles(ctx context.Context, root string, noIgnore bool, fn func(path, rel string) bool) error {
	var gi *gitignoreMatcher
	if !noIgnore {
		gi = newGitignoreMatcher(root)
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		slashRel := filepath.ToSlash(rel)
		if p == root {
			slashRel = filepath.Base(p)
		}
		if d.IsDir() {
			if p != root {
				if vcsDirs[d.Name()] || (!noIgnore && skipDirs[d.Name()]) {
					return filepath.SkipDir
				}
				if gi != nil && gi.ignored(slashRel, true) {
					return filepath.SkipDir
				}
			}
			if gi != nil {
				dirRel := slashRel
				if p == root {
					dirRel = ""
				}
				gi.loadDir(p, dirRel)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			if p != root || d.Type()&fs.ModeSymlink == 0 {
				return nil
			}
			if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
				return nil
			}
		}
		if gi != nil && p != root && gi.ignored(slashRel, false) {
			return nil
		}
		if !fn(p, slashRel) {
			return filepath.SkipAll
		}
		return nil
	})
}

// globRegexp compiles a glob supporting *, **, ?, [...] and {a,b} into a regexp.
func globRegexp(pattern string) (*regexp.Regexp, error) {
	pattern = strings.ReplaceAll(pattern, `\`, "/")
	var b strings.Builder
	b.WriteString("^")
	depth := 0
	for i := 0; i < len(pattern); {
		switch {
		case strings.HasPrefix(pattern[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 3
		case strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(".*")
			i += 2
		case pattern[i] == '*':
			b.WriteString("[^/]*")
			i++
		case pattern[i] == '?':
			b.WriteString("[^/]")
			i++
		case pattern[i] == '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				i++
			} else {
				cls := pattern[i+1 : i+1+end]
				if cls == "" {
					b.WriteString(`\[\]`)
				} else {
					if cls[0] == '!' {
						cls = "^" + cls[1:]
					}
					b.WriteString("[")
					b.WriteString(cls)
					b.WriteString("]")
				}
				i += end + 2
			}
		case pattern[i] == '{':
			b.WriteString("(?:")
			depth++
			i++
		case pattern[i] == '}' && depth > 0:
			b.WriteString(")")
			depth--
			i++
		case pattern[i] == ',' && depth > 0:
			b.WriteString("|")
			i++
		default:
			r, size := utf8.DecodeRuneInString(pattern[i:])
			b.WriteString(regexp.QuoteMeta(string(r)))
			i += size
		}
	}
	if depth > 0 {
		return nil, errors.New("unclosed '{' in glob pattern")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func globMatch(re *regexp.Regexp, pattern, p, rel string) bool {
	if !strings.Contains(strings.ReplaceAll(pattern, `\`, "/"), "/") {
		return re.MatchString(filepath.Base(p))
	}
	return re.MatchString(rel)
}

// IsBinary reports whether the leading 8 KiB of data contains a NUL byte.
func IsBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

func isBinary(data []byte) bool { return IsBinary(data) }
