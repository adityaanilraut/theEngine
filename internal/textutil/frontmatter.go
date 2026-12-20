package textutil

import "strings"

// Frontmatter parses optional leading YAML-style frontmatter delimited by ---
// lines, returning the key/value metadata map and the remaining body text.
func Frontmatter(s string) (map[string]string, string) {
	meta := map[string]string{}
	s = strings.TrimPrefix(s, "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return meta, s
	}
	lines := strings.Split(rest, "\n")
	end := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return meta, s
	}
	var curKey, blockMode string
	for _, line := range lines[:end] {
		if curKey != "" && blockMode != "" && strings.TrimSpace(line) == "" {
			if meta[curKey] != "" {
				meta[curKey] += "\n"
			}
			continue
		}
		if curKey != "" && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			part := strings.TrimSpace(line)
			sep := " "
			if blockMode == "|" {
				sep = "\n"
			}
			if meta[curKey] == "" {
				meta[curKey] = part
			} else if blockMode != "|" && strings.HasSuffix(meta[curKey], "\n") {
				meta[curKey] += part
			} else {
				meta[curKey] += sep + part
			}
			continue
		}
		curKey, blockMode = "", ""
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch v {
		case ">", ">-", "|", "|-":
			curKey = k
			blockMode = v[:1]
			meta[k] = ""
		default:
			curKey = k
			meta[k] = unquoteYAML(v)
		}
	}
	body := strings.Join(lines[end+1:], "\n")
	return meta, strings.TrimSpace(body)
}

func unquoteYAML(v string) string {
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}
