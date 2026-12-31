package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"
	_ "image/png"
	"strings"
)

func clampU8(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func resizeBilinearRGBA(src image.Image, newW, newH int) *image.RGBA {
	b := src.Bounds()
	srcW := b.Dx()
	srcH := b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	if srcW <= 0 || srcH <= 0 || newW <= 0 || newH <= 0 {
		return dst
	}
	scaleX := float64(srcW) / float64(newW)
	scaleY := float64(srcH) / float64(newH)

	readRGBA := func(x, y int) (uint32, uint32, uint32, uint32) {
		if x < 0 {
			x = 0
		} else if x >= srcW {
			x = srcW - 1
		}
		if y < 0 {
			y = 0
		} else if y >= srcH {
			y = srcH - 1
		}
		return src.At(b.Min.X+x, b.Min.Y+y).RGBA()
	}

	for dy := 0; dy < newH; dy++ {
		sy := (float64(dy)+0.5)*scaleY - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		fy := sy - float64(y0)
		invFY := 1.0 - fy
		rowOff := dy * dst.Stride

		for dx := 0; dx < newW; dx++ {
			sx := (float64(dx)+0.5)*scaleX - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			fx := sx - float64(x0)
			invFX := 1.0 - fx

			r00, g00, b00, a00 := readRGBA(x0, y0)
			r10, g10, b10, a10 := readRGBA(x1, y0)
			r01, g01, b01, a01 := readRGBA(x0, y1)
			r11, g11, b11, a11 := readRGBA(x1, y1)

			w00 := invFX * invFY
			w10 := fx * invFY
			w01 := invFX * fy
			w11 := fx * fy

			r := float64(r00)*w00 + float64(r10)*w10 + float64(r01)*w01 + float64(r11)*w11
			g := float64(g00)*w00 + float64(g10)*w10 + float64(g01)*w01 + float64(g11)*w11
			bl := float64(b00)*w00 + float64(b10)*w10 + float64(b01)*w01 + float64(b11)*w11
			a := float64(a00)*w00 + float64(a10)*w10 + float64(a01)*w01 + float64(a11)*w11

			dst.Pix[rowOff+dx*4+0] = clampU8(r / 257.0)
			dst.Pix[rowOff+dx*4+1] = clampU8(g / 257.0)
			dst.Pix[rowOff+dx*4+2] = clampU8(bl / 257.0)
			dst.Pix[rowOff+dx*4+3] = clampU8(a / 257.0)
		}
	}
	return dst
}

// DownscaleDataURL proportionally resizes PNG/JPEG data URLs so max(width, height) <= maxDim
// and re-encodes resized images as JPEG (Quality 85).
func DownscaleDataURL(dataURL string, maxDim int) string {
	if maxDim <= 0 {
		maxDim = 1024
	}
	head := dataURL
	if len(head) > 64 {
		head = head[:64]
	}
	headLower := strings.ToLower(head)
	if !strings.HasPrefix(headLower, "data:image/") {
		return dataURL
	}
	sep := strings.Index(headLower, ";base64,")
	if sep < 0 {
		return dataURL
	}
	raw, err := base64.StdEncoding.DecodeString(dataURL[sep+len(";base64,"):])
	if err != nil {
		return dataURL
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return dataURL
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || (w <= maxDim && h <= maxDim) {
		return dataURL
	}
	var newW, newH int
	if w >= h {
		newW = maxDim
		newH = (h*maxDim + w/2) / w
	} else {
		newH = maxDim
		newW = (w*maxDim + h/2) / h
	}
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}
	dst := resizeBilinearRGBA(img, newW, newH)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}); err != nil {
		return dataURL
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(out.Bytes())
}

func isImageURLBlock(item any) bool {
	m, ok := item.(map[string]any)
	if !ok || m == nil {
		return false
	}
	if t, ok := m["type"].(string); ok && strings.EqualFold(t, "image_url") {
		return true
	}
	_, has := m["image_url"]
	return has
}

func contentHasImageURL(content any) bool {
	switch parts := content.(type) {
	case []any:
		for _, item := range parts {
			if isImageURLBlock(item) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range parts {
			if isImageURLBlock(item) {
				return true
			}
		}
	}
	return false
}

// StripOldImages keeps image_url blocks only on the latest user message and
// replaces earlier image_url blocks with "[image scrubbed from history]".
func StripOldImages(messages []map[string]any) {
	lastUserIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i] == nil {
			continue
		}
		if role, _ := messages[i]["role"].(string); strings.EqualFold(role, "user") {
			lastUserIdx = i
			break
		}
	}
	for i, m := range messages {
		if i == lastUserIdx || m == nil {
			continue
		}
		switch content := m["content"].(type) {
		case []any:
			changed := false
			for j, item := range content {
				if isImageURLBlock(item) {
					content[j] = map[string]any{"type": "text", "text": "[image scrubbed from history]"}
					changed = true
				}
			}
			if changed {
				m["content"] = content
			}
		case []map[string]any:
			changed := false
			for j, item := range content {
				if isImageURLBlock(item) {
					content[j] = map[string]any{"type": "text", "text": "[image scrubbed from history]"}
					changed = true
				}
			}
			if changed {
				m["content"] = content
			}
		}
	}
}

func downscaleImageBlock(item any, maxDim int) {
	m, ok := item.(map[string]any)
	if !ok || !isImageURLBlock(m) {
		return
	}
	if imgObj, ok := m["image_url"].(map[string]any); ok {
		if u, ok := imgObj["url"].(string); ok && u != "" {
			imgObj["url"] = DownscaleDataURL(u, maxDim)
		}
	}
}

func DownscaleMessageImages(messages []map[string]any, maxDim int) {
	for _, m := range messages {
		if m == nil {
			continue
		}
		switch content := m["content"].(type) {
		case []any:
			for _, item := range content {
				downscaleImageBlock(item, maxDim)
			}
		case []map[string]any:
			for _, item := range content {
				downscaleImageBlock(item, maxDim)
			}
		}
	}
}

func ProcessOutboundImages(rawMsgs []any, maxDim int) {
	views := make([]map[string]any, 0, len(rawMsgs))
	for _, item := range rawMsgs {
		if m, ok := item.(map[string]any); ok {
			views = append(views, m)
		}
	}
	StripOldImages(views)
	DownscaleMessageImages(views, maxDim)
}

func replaceTextPreservingImages(m map[string]any, newText string) {
	if m == nil {
		return
	}
	if !contentHasImageURL(m["content"]) {
		m["content"] = newText
		return
	}
	out := []any{map[string]any{"type": "text", "text": newText}}
	switch parts := m["content"].(type) {
	case []any:
		for _, item := range parts {
			if isImageURLBlock(item) {
				out = append(out, item)
			}
		}
	case []map[string]any:
		for _, item := range parts {
			if isImageURLBlock(item) {
				out = append(out, item)
			}
		}
	}
	m["content"] = out
}
