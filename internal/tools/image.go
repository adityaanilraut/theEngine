package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"strings"
)

// MaxImageBytes is the maximum raw size of a single image attached by a tool or @path.
const MaxImageBytes = 10 << 20

// ImageAttachment is an image returned by a tool alongside its text output.
type ImageAttachment struct {
	Label    string // file path, URL, or tool label
	MIMEType string // e.g. "image/png", "image/jpeg", "image/gif", "image/webp"
	Data     string // base64-encoded image bytes
}

type imageCollectorKey struct{}

// WithImageCollector attaches a callback to ctx that tools call via AttachImage
// to return visual content to the agent.
func WithImageCollector(ctx context.Context, fn func(ImageAttachment)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, imageCollectorKey{}, fn)
}

// AttachImage delivers an image attachment to the collector on ctx, if any.
func AttachImage(ctx context.Context, img ImageAttachment) {
	if fn, ok := ctx.Value(imageCollectorKey{}).(func(ImageAttachment)); ok && fn != nil {
		fn(img)
	}
}

func attachImage(ctx context.Context, prefix, label, mimeType string, data []byte) string {
	AttachImage(ctx, ImageAttachment{
		Label:    label,
		MIMEType: mimeType,
		Data:     base64.StdEncoding.EncodeToString(data),
	})
	if w, h, ok := ImageDimensions(data); ok {
		return fmt.Sprintf("%s (%s, %dx%d, %d bytes)", prefix, mimeType, w, h, len(data))
	}
	return fmt.Sprintf("%s (%s, %d bytes)", prefix, mimeType, len(data))
}

// IsSupportedImageMIME reports whether mimeType is a raster image format
// widely supported by OpenAI-compatible vision APIs.
func IsSupportedImageMIME(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// DetectImageMIME sniffs data and returns a supported vision image MIME type.
func DetectImageMIME(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	mt := http.DetectContentType(data)
	if IsSupportedImageMIME(mt) {
		return mt, true
	}
	return "", false
}

// ImageDimensions decodes the width and height of standard raster images
// (PNG, JPEG, GIF) without decoding the full pixel buffer.
func ImageDimensions(data []byte) (width, height int, ok bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}
