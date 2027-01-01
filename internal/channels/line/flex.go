package line

import "fmt"

// FlexTextBox builds a LINE Flex `text` component. Additional key/value pairs
// are merged into the component map (e.g. "size"/"md", "weight"/"bold",
// "wrap"/true). Exported so hook packages can reuse the primitive.
func FlexTextBox(text string, kv ...any) map[string]any {
	m := map[string]any{
		"type": "text",
		"text": text,
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if key, ok := kv[i].(string); ok {
			m[key] = kv[i+1]
		}
	}
	return m
}

// FlexButton builds a LINE Flex `button` component whose action is a postback
// with the given `data` payload. The displayText mirrors the label so the
// sending user sees what they tapped in their chat history.
func FlexButton(label, postbackData string) map[string]any {
	return map[string]any{
		"type":   "button",
		"style":  "secondary",
		"height": "sm",
		"action": map[string]any{
			"type":        "postback",
			"label":       label,
			"data":        postbackData,
			"displayText": label,
		},
	}
}

// FlexSeparator builds a separator component with pixel margin.
func FlexSeparator(margin int) map[string]any {
	return map[string]any{
		"type":   "separator",
		"margin": fmt.Sprintf("%dpx", margin),
	}
}

// FlexKVRow builds a horizontal key/value row, a common pattern for summary
// bubbles. The key column is narrower and grey; the value wraps.
func FlexKVRow(key, value string) map[string]any {
	return map[string]any{
		"type":    "box",
		"layout":  "horizontal",
		"spacing": "md",
		"contents": []map[string]any{
			FlexTextBox(key, "size", "sm", "color", "#868e96", "flex", 2),
			FlexTextBox(value, "size", "sm", "flex", 5, "wrap", true),
		},
	}
}
