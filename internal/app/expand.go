package app

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

const (
	maxAtFileBytes  = 16 << 10
	maxAtTotalBytes = 32 << 10
	maxAtImages     = 5
)

// expandAtFiles finds @path tokens in input that refer to existing regular
// files: text files are appended in <file> blocks, and supported raster images
// (PNG, JPEG, GIF, WebP) are returned as multimodal image attachments.
// Tokens that do not match an existing file (such as @mentions in prose) are
// left untouched.
func expandAtFiles(input string, log func(string), scopes ...*tools.Workspace) (string, []llm.Image) {
	seen := map[string]bool{}
	var blocks []string
	var images []llm.Image
	total := 0
	for _, ref := range textutil.FileReferences(input) {
		if !ref.Closed || ref.Path == "" {
			continue
		}
		path, ok := resolveAtPath(ref.Path, ref.Quoted)
		if !ok {
			continue
		}
		label := path
		if len(scopes) > 0 && scopes[0] != nil {
			checked, err := scopes[0].Resolve(path)
			if err != nil {
				if log != nil {
					log(err.Error())
				}
				continue
			}
			path = checked
		}
		if seen[path] {
			continue
		}
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if fi.Size() > tools.MaxImageBytes {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		probe := data
		if len(probe) > 8000 {
			probe = probe[:8000]
		}
		if mimeType, ok := tools.DetectImageMIME(probe); ok {
			if len(images) >= maxAtImages {
				continue
			}
			seen[path] = true
			images = append(images, llm.Image{
				MIMEType: mimeType,
				Data:     base64.StdEncoding.EncodeToString(data),
			})
			if log != nil {
				log("▸ attached image @" + ref.Path)
			}
			continue
		}
		if total >= maxAtTotalBytes {
			continue
		}
		if tools.IsBinary(probe) {
			continue
		}
		limit := min(maxAtFileBytes, maxAtTotalBytes-total)
		truncated := false
		if len(data) > limit {
			data = data[:limit]
			truncated = true
		}
		total += len(data)
		seen[path] = true
		body := string(data)
		if truncated {
			body += "\n... [truncated]"
		}
		blocks = append(blocks, fmt.Sprintf("<file path=%q>\n%s\n</file>", label, body))
		if log != nil {
			log("▸ attached @" + label)
		}
	}
	if len(blocks) == 0 {
		return input, images
	}
	return input + "\n\n" + strings.Join(blocks, "\n\n"), images
}

func resolveAtPath(raw string, quoted bool) (string, bool) {
	candidates := []string{raw}
	if trimmed := strings.TrimRight(raw, ".,;:!?)]}"); !quoted && trimmed != "" && trimmed != raw {
		candidates = append(candidates, trimmed)
	}
	for _, p := range candidates {
		fi, err := os.Stat(p)
		if err == nil && fi.Mode().IsRegular() {
			return p, true
		}
	}
	return "", false
}
