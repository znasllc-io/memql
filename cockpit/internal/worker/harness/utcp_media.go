package harness

import "encoding/json"

// The engine validates image receipts before producing a native mixed-media
// result. Preserve the image modality when resuming the provider.
type toolBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

func imageResult(raw json.RawMessage) []toolBlock {
	var blocks []toolBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	image := false
	for _, b := range blocks {
		switch b.Type {
		case "text":
		case "image":
			if b.Data == "" || (b.MimeType != "image/png" && b.MimeType != "image/jpeg") {
				return nil
			}
			image = true
		default:
			return nil
		}
	}
	if !image {
		return nil
	}
	return blocks
}

func codexToolResult(raw json.RawMessage) any {
	blocks := imageResult(raw)
	if len(blocks) == 0 {
		return dynamicResult(true, string(raw))
	}
	items := make([]map[string]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "image" {
			items = append(items, map[string]string{"type": "inputImage", "imageUrl": "data:" + b.MimeType + ";base64," + b.Data})
		} else {
			items = append(items, map[string]string{"type": "inputText", "text": b.Text})
		}
	}
	return map[string]any{"success": true, "contentItems": items}
}

func claudeToolResult(name string, raw json.RawMessage) (string, bool) {
	header := "UTCP result for " + name + " (data):"
	blocks := imageResult(raw)
	if len(blocks) == 0 {
		return header + "\n" + string(raw), false
	}
	content := []map[string]any{{"type": "text", "text": header}}
	for _, b := range blocks {
		if b.Type == "image" {
			content = append(content, map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": b.MimeType, "data": b.Data}})
		} else {
			content = append(content, map[string]any{"type": "text", "text": b.Text})
		}
	}
	event, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}})
	return string(event) + "\n", true
}
