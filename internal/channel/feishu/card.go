package feishu

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"notify-hub/internal/channel"
)

const (
	maxSingleLen = 3800
	maxSplitLen  = 12000
	summaryLen   = 1500
)

type cardConfig struct {
	UpdateMulti bool   `json:"update_multi"`
	WidthMode   string `json:"width_mode"`
}

type cardText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardBehavior struct {
	Type  string            `json:"type"`
	Value map[string]string `json:"value"`
}

type cardButton struct {
	Tag       string         `json:"tag"`
	Text      cardText       `json:"text"`
	Type      string         `json:"type"`
	Behaviors []cardBehavior `json:"behaviors"`
}

type cardColumn struct {
	Tag      string       `json:"tag"`
	Width    string       `json:"width"`
	Elements []cardButton `json:"elements"`
}

type cardElement struct {
	Tag               string       `json:"tag"`
	Content           string       `json:"content,omitempty"`
	FlexMode          string       `json:"flex_mode,omitempty"`
	HorizontalSpacing string       `json:"horizontal_spacing,omitempty"`
	Columns           []cardColumn `json:"columns,omitempty"`
}

type cardBody struct {
	Elements []cardElement `json:"elements"`
}

type interactiveCard struct {
	Schema string     `json:"schema"`
	Config cardConfig `json:"config"`
	Body   cardBody   `json:"body"`
}

func buildCardJSON(text string, buttons [][]channel.Button) (string, error) {
	elements := make([]cardElement, 0, 1+len(buttons))
	elements = append(elements, cardElement{
		Tag:     "markdown",
		Content: normalizeMarkdownBlocks(text),
	})
	for _, row := range buttons {
		if len(row) == 0 {
			continue
		}
		columns := make([]cardColumn, 0, len(row))
		for _, btn := range row {
			btnType := "default"
			if strings.Contains(btn.Text, "🛑") {
				btnType = "danger"
			}
			columns = append(columns, cardColumn{
				Tag:   "column",
				Width: "auto",
				Elements: []cardButton{{
					Tag:  "button",
					Text: cardText{Tag: "plain_text", Content: btn.Text},
					Type: btnType,
					Behaviors: []cardBehavior{{
						Type:  "callback",
						Value: map[string]string{"data": btn.Data},
					}},
				}},
			})
		}
		elements = append(elements, cardElement{
			Tag:               "column_set",
			FlexMode:          "flow",
			HorizontalSpacing: "small",
			Columns:           columns,
		})
	}
	raw, err := json.Marshal(interactiveCard{
		Schema: "2.0",
		Config: cardConfig{UpdateMulti: true, WidthMode: "fill"},
		Body:   cardBody{Elements: elements},
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func splitText(text string, maxRunes int) []string {
	if text == "" || maxRunes <= 0 {
		return nil
	}
	parts := make([]string, 0, utf8.RuneCountInString(text)/maxRunes+1)
	for len(text) > 0 {
		if utf8.RuneCountInString(text) <= maxRunes {
			parts = append(parts, text)
			break
		}
		end := runeByteLimit(text, maxRunes)
		cut := chooseMarkdownCut(text[:end])
		chunk, next := splitWithFence(text, cut)
		if len(next) >= len(text) || utf8.RuneCountInString(chunk) > maxRunes {
			retryCut := end
			if maxRunes > 4 {
				retryCut = runeByteLimit(text, maxRunes-4)
			}
			chunk, next = splitWithFence(text, retryCut)
		}
		if len(next) >= len(text) || utf8.RuneCountInString(chunk) > maxRunes {
			chunk, next = text[:end], text[end:]
		}
		parts = append(parts, chunk)
		text = next
	}
	return parts
}

func splitWithFence(text string, cut int) (string, string) {
	chunk := text[:cut]
	rest := text[cut:]
	fence := openCodeFence(chunk)
	if fence == "" || len(rest) == 0 {
		return chunk, rest
	}
	return strings.TrimSuffix(chunk, "\n") + "\n```", fence + "\n" + rest
}

func runeByteLimit(text string, maxRunes int) int {
	count := 0
	for index := range text {
		if count == maxRunes {
			return index
		}
		count++
	}
	return len(text)
}

func chooseMarkdownCut(window string) int {
	minPrefer := len(window) / 3
	inFence := false
	bestBlank := -1
	bestSafe := -1
	lastNL := -1
	offset := 0
	for offset < len(window) {
		nl := strings.IndexByte(window[offset:], '\n')
		if nl < 0 {
			break
		}
		line := strings.TrimSpace(window[offset : offset+nl])
		end := offset + nl + 1
		lastNL = end
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
		}
		if !inFence {
			if line == "" && end >= minPrefer {
				bestBlank = end
			}
			if !strings.HasPrefix(line, "|") && end >= minPrefer {
				bestSafe = end
			}
		}
		offset = end
	}
	if bestBlank > 0 {
		return bestBlank
	}
	if bestSafe > 0 {
		return bestSafe
	}
	if lastNL > 0 {
		return lastNL
	}
	return len(window)
}

func normalizeMarkdownBlocks(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines)+4)
	inFence := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence && i > 0 && strings.TrimSpace(lines[i-1]) != "" && isMarkdownBlockStart(lines[i-1], trimmed) {
			out = append(out, "")
		}
		out = append(out, line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
		}
	}
	return strings.Join(out, "\n")
}

func isMarkdownBlockStart(prevRaw, trimmed string) bool {
	prev := strings.TrimSpace(prevRaw)
	if strings.HasPrefix(trimmed, "```") || isMarkdownHeading(trimmed) || strings.HasPrefix(trimmed, "> ") || trimmed == "---" {
		return true
	}
	return strings.HasPrefix(trimmed, "|") && !strings.HasPrefix(prev, "|")
}

func isMarkdownHeading(trimmed string) bool {
	hashes := 0
	for hashes < len(trimmed) && hashes < 6 && trimmed[hashes] == '#' {
		hashes++
	}
	return hashes > 0 && hashes < len(trimmed) && trimmed[hashes] == ' '
}

func openCodeFence(chunk string) string {
	fence := ""
	for _, rawLine := range strings.Split(chunk, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "```") {
			continue
		}
		if fence == "" {
			fence = line
			continue
		}
		fence = ""
	}
	return fence
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for index := range text {
		if count == limit {
			return text[:index]
		}
		count++
	}
	return text
}
