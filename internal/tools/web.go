package tools

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/textutil"
)

const (
	webDefaultTimeout  = 30 * time.Second
	webMaxTimeout      = 120 * time.Second
	webMaxBodyBytes    = 2 << 20 // 2 MiB raw download cap
	webDefaultMaxChars = 20000
)

var webHTTP = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}()

func webFetch() *Tool {
	return &Tool{
		Name:        "web_fetch",
		Description: "Fetch the contents of an HTTP or HTTPS URL (read-only). Converts HTML pages to readable text while preserving HTTP(S) links by default; set raw=true for unmodified response text.",
		Params: Object([]string{"url"}, map[string]any{
			"url":       Param("string", "HTTP or HTTPS URL to fetch"),
			"max_chars": Param("integer", "Maximum characters to return (default 20000, max 30000)"),
			"raw":       Param("boolean", "Return raw response body without HTML-to-text conversion"),
			"timeout":   Param("integer", "Timeout in seconds (default 30, max 120)"),
		}),
		MainArgKey: "url",
		ReadOnly:   true,
		Run: Typed(func(ctx context.Context, in struct {
			URL      string
			MaxChars int  `json:"max_chars"`
			Raw      bool `json:"raw"`
			Timeout  int  `json:"timeout"`
		}) (string, error) {
			rawURL := strings.TrimSpace(in.URL)
			if rawURL == "" {
				return "", errors.New("url is required")
			}
			u, err := parseHTTPURL(rawURL)
			if err != nil {
				return "", errors.New("url must be a valid http:// or https:// URL")
			}
			timeout := webDefaultTimeout
			if in.Timeout > 0 {
				timeout = min(time.Duration(in.Timeout)*time.Second, webMaxTimeout)
			}
			maxChars := webDefaultMaxChars
			if in.MaxChars > 0 {
				maxChars = min(in.MaxChars, readMaxBytes)
			}
			reqCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
			if err != nil {
				return "", err
			}
			req.Header.Set("User-Agent", "theEngine/1.0")
			req.Header.Set("Accept", "text/markdown, text/html, application/json, text/plain;q=0.9, */*;q=0.8")

			resp, err := webHTTP.Do(req)
			if err != nil {
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					return "", fmt.Errorf("timed out after %s", timeout)
				}
				return "", err
			}
			defer resp.Body.Close()

			ct := resp.Header.Get("Content-Type")
			mediaType, _, _ := mime.ParseMediaType(ct)
			mediaType = strings.ToLower(mediaType)
			isImage := IsSupportedImageMIME(mediaType)
			if !isImage && isBinaryMediaType(mediaType) {
				return "", fmt.Errorf("binary content type %q (HTTP %s)", mediaType, resp.Status)
			}

			maxDownload := int64(webMaxBodyBytes)
			if isImage {
				maxDownload = MaxImageBytes
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
			if err != nil {
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					return "", fmt.Errorf("timed out after %s", timeout)
				}
				return "", err
			}
			if isImage {
				if int64(len(body)) > maxDownload {
					return "", fmt.Errorf("image response too large (max %d bytes)", maxDownload)
				}
				if detected, ok := DetectImageMIME(body); ok {
					mediaType = detected
				}
				if resp.StatusCode >= 400 {
					return fmt.Sprintf("URL: %s\nStatus: %s\nContent-Type: %s", resp.Request.URL.String(), resp.Status, ct), fmt.Errorf("HTTP %s", resp.Status)
				}
				return attachFetchedImage(ctx, resp, ct, mediaType, body), nil
			}
			bodyClipped := false
			if len(body) > webMaxBodyBytes {
				body = body[:webMaxBodyBytes]
				bodyClipped = true
			}
			if len(body) > 0 && isBinary(body) {
				if detected, ok := DetectImageMIME(body); ok && resp.StatusCode < 400 {
					return attachFetchedImage(ctx, resp, ct, detected, body), nil
				}
				return "", fmt.Errorf("binary response body (content-type: %s)", ct)
			}

			text := string(body)
			title := ""
			if !in.Raw && looksLikeHTML(mediaType, text) {
				title, text = htmlToText(text, resp.Request.URL)
			}
			text = strings.TrimSpace(text)

			var b strings.Builder
			fmt.Fprintf(&b, "URL: %s\nStatus: %s\n", resp.Request.URL.String(), resp.Status)
			if ct != "" {
				fmt.Fprintf(&b, "Content-Type: %s\n", ct)
			}
			if title != "" {
				fmt.Fprintf(&b, "Title: %s\n", title)
			}
			b.WriteString("\n")

			if len(text) == 0 {
				b.WriteString("(empty body)")
			} else if len(text) > maxChars {
				b.WriteString(textutil.Clip(text, maxChars))
				fmt.Fprintf(&b, "\n\n... [truncated; %d more bytes]", len(text)-maxChars)
			} else {
				b.WriteString(text)
				if bodyClipped {
					b.WriteString("\n\n... [response exceeded 2 MiB download limit]")
				}
			}

			if resp.StatusCode >= 400 {
				return b.String(), fmt.Errorf("HTTP %s", resp.Status)
			}
			return b.String(), nil
		}),
	}
}

func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("invalid http/https URL")
	}
	return u, nil
}

func attachFetchedImage(ctx context.Context, resp *http.Response, ct, mediaType string, body []byte) string {
	urlStr := resp.Request.URL.String()
	desc := attachImage(ctx, "Fetched image", urlStr, mediaType, body)
	return fmt.Sprintf("URL: %s\nStatus: %s\nContent-Type: %s\n\n%s", urlStr, resp.Status, ct, desc)
}

func isBinaryMediaType(mt string) bool {
	if mt == "" {
		return false
	}
	for _, prefix := range []string{"image/", "video/", "audio/", "font/"} {
		if strings.HasPrefix(mt, prefix) {
			return true
		}
	}
	switch mt {
	case "application/octet-stream", "application/pdf", "application/zip",
		"application/gzip", "application/x-gzip", "application/wasm":
		return true
	}
	return false
}

func looksLikeHTML(mediaType, body string) bool {
	if mediaType == "text/html" || mediaType == "application/xhtml+xml" {
		return true
	}
	if mediaType != "" {
		return false
	}
	trimmed := strings.TrimSpace(body)
	if len(trimmed) > 512 {
		trimmed = trimmed[:512]
	}
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html")
}

// htmlToText extracts the <title> and readable plain text from HTML using only
// the standard library, appending resolved HTTP(S) link targets.
func htmlToText(src string, base *url.URL) (title, text string) {
	var out strings.Builder
	var titleBuf strings.Builder
	skipTag := ""
	inTitle := false
	preDepth := 0
	activeHref := ""
	linkStart := 0
	flushLink := func() {
		if activeHref == "" {
			return
		}
		label := ""
		if linkStart <= out.Len() {
			label = strings.TrimSpace(out.String()[linkStart:])
		}
		if label != "" && !strings.Contains(label, activeHref) {
			out.WriteString(" (")
			out.WriteString(activeHref)
			out.WriteByte(')')
		}
		activeHref = ""
	}

	i := 0
	for i < len(src) {
		lt := strings.IndexByte(src[i:], '<')
		if lt < 0 {
			writeHTMLText(&out, &titleBuf, src[i:], skipTag != "", inTitle, preDepth > 0)
			break
		}
		if lt > 0 {
			writeHTMLText(&out, &titleBuf, src[i:i+lt], skipTag != "", inTitle, preDepth > 0)
			i += lt
		}
		// HTML comment <!-- ... -->
		if strings.HasPrefix(src[i:], "<!--") {
			end := strings.Index(src[i+4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}
		gt := findTagEnd(src, i+1)
		if gt < 0 {
			writeHTMLText(&out, &titleBuf, src[i:], skipTag != "", inTitle, preDepth > 0)
			break
		}
		rawTag := strings.TrimSpace(src[i+1 : gt])
		i = gt + 1
		if rawTag == "" || rawTag[0] == '!' || rawTag[0] == '?' {
			continue
		}
		closing := false
		if rawTag[0] == '/' {
			closing = true
			rawTag = strings.TrimSpace(rawTag[1:])
		}
		selfClosing := strings.HasSuffix(rawTag, "/")
		name := tagName(rawTag)
		if name == "" {
			continue
		}

		if skipTag != "" {
			if closing && name == skipTag {
				skipTag = ""
			}
			continue
		}
		if !closing && !selfClosing && isSkipTag(name) {
			skipTag = name
			continue
		}
		if name == "title" {
			inTitle = !closing && !selfClosing
			continue
		}
		if name == "a" && !inTitle {
			if closing {
				flushLink()
			} else if !selfClosing {
				flushLink()
				if href := resolveLink(extractHref(rawTag), base); href != "" {
					activeHref = href
					linkStart = out.Len()
				}
			}
			continue
		}
		if name == "pre" {
			if closing {
				if preDepth > 0 {
					preDepth--
				}
				out.WriteString("\n\n")
			} else if !selfClosing {
				out.WriteString("\n\n")
				preDepth++
			}
			continue
		}
		if isBlockTag(name) {
			if !closing && name == "li" {
				out.WriteString("\n- ")
			} else if !closing && (name == "h1" || name == "h2" || name == "h3" || name == "h4" || name == "h5" || name == "h6" || name == "p") {
				out.WriteString("\n\n")
			} else {
				out.WriteByte('\n')
			}
		} else if name == "td" || name == "th" {
			if !closing {
				out.WriteByte('\t')
			}
		}
	}

	flushLink()
	title = strings.Join(strings.Fields(html.UnescapeString(titleBuf.String())), " ")
	return title, normalizeWhitespace(out.String())
}

func extractHref(rawTag string) string {
	// Skip the tag name itself.
	i := 0
	for i < len(rawTag) && rawTag[i] != ' ' && rawTag[i] != '\t' && rawTag[i] != '\n' && rawTag[i] != '\r' && rawTag[i] != '/' {
		i++
	}
	for i < len(rawTag) {
		for i < len(rawTag) && (rawTag[i] == ' ' || rawTag[i] == '\t' || rawTag[i] == '\n' || rawTag[i] == '\r' || rawTag[i] == '/') {
			i++
		}
		if i >= len(rawTag) {
			break
		}
		nameStart := i
		for i < len(rawTag) && rawTag[i] != '=' && rawTag[i] != ' ' && rawTag[i] != '\t' && rawTag[i] != '\n' && rawTag[i] != '\r' && rawTag[i] != '/' {
			i++
		}
		attrName := strings.ToLower(rawTag[nameStart:i])
		for i < len(rawTag) && (rawTag[i] == ' ' || rawTag[i] == '\t' || rawTag[i] == '\n' || rawTag[i] == '\r') {
			i++
		}
		if i >= len(rawTag) || rawTag[i] != '=' {
			continue
		}
		i++
		for i < len(rawTag) && (rawTag[i] == ' ' || rawTag[i] == '\t' || rawTag[i] == '\n' || rawTag[i] == '\r') {
			i++
		}
		if i >= len(rawTag) {
			break
		}
		var val string
		if rawTag[i] == '"' || rawTag[i] == '\'' {
			q := rawTag[i]
			i++
			valStart := i
			for i < len(rawTag) && rawTag[i] != q {
				i++
			}
			val = rawTag[valStart:i]
			if i < len(rawTag) {
				i++
			}
		} else {
			valStart := i
			for i < len(rawTag) && rawTag[i] != ' ' && rawTag[i] != '\t' && rawTag[i] != '\n' && rawTag[i] != '\r' {
				i++
			}
			val = rawTag[valStart:i]
		}
		if attrName == "href" {
			return html.UnescapeString(val)
		}
	}
	return ""
}

func resolveLink(raw string, base *url.URL) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "#") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

func findTagEnd(s string, start int) int {
	var quote byte
	for i := start; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func tagName(raw string) string {
	end := 0
	for end < len(raw) {
		c := raw[end]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '/' {
			break
		}
		end++
	}
	return strings.ToLower(raw[:end])
}

func isSkipTag(name string) bool {
	switch name {
	case "script", "style", "noscript", "svg", "template":
		return true
	}
	return false
}

func isBlockTag(name string) bool {
	switch name {
	case "p", "div", "br", "hr", "li", "tr", "ul", "ol", "table",
		"h1", "h2", "h3", "h4", "h5", "h6",
		"section", "article", "header", "footer", "nav", "main",
		"aside", "blockquote", "dt", "dd", "figcaption":
		return true
	}
	return false
}

func writeHTMLText(out, titleBuf *strings.Builder, chunk string, skip, inTitle, inPre bool) {
	if skip || chunk == "" {
		return
	}
	if inTitle {
		titleBuf.WriteString(chunk)
		return
	}
	decoded := html.UnescapeString(chunk)
	if inPre {
		out.WriteString(decoded)
		return
	}
	// Collapse inline whitespace to single spaces while letting block tags manage newlines.
	prevSpace := false
	for _, r := range decoded {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if !prevSpace {
				out.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		out.WriteRune(r)
	}
}

func normalizeWhitespace(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	blank := 0
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(trimmed) == "" {
			if len(out) == 0 {
				continue
			}
			blank++
			if blank <= 1 {
				out = append(out, "")
			}
			continue
		}
		blank = 0
		if !strings.HasPrefix(trimmed, "  ") && !strings.HasPrefix(trimmed, "\t") {
			trimmed = strings.TrimLeft(trimmed, " ")
		}
		out = append(out, trimmed)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
