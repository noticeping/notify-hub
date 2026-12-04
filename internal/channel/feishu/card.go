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
	WideScreenMode bool `json:"wide_screen_mode"`
}

type cardText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardButton struct {
	Tag   string            `json:"tag"`
	Text  cardText          `json:"text"`
	Type  string            `json:"type"`
	Value map[string]string `json:"value"`
}

type cardElement struct {
	Tag     string       `json:"tag"`
	Content string       `json:"content,omitempty"`
	Actions []cardButton `json:"actions,omitempty"`
}

type interactiveCard struct {
	Config   cardConfig    `json:"config"`
	Elements []cardElement `json:"elements"`
}

func buildCardJSON(text string, buttons [][]channel.Button) (string, error) {
	elements := make([]cardElement, 0, 1+len(buttons))
	elements = append(elements, cardElement{
		Tag:     "markdown",
		Content: text,
	})
	for _, row := range buttons {
		if len(row) == 0 {
			continue
		}
		actions := make([]cardButton, 0, len(row))
		for _, btn := range row {
			btnType := "default"
			if strings.Contains(btn.Text, "🛑") {
				btnType = "danger"
			}
			actions = append(actions, cardButton{
				Tag:   "button",
				Text:  cardText{Tag: "plain_text", Content: btn.Text},
				Type:  btnType,
				Value: map[string]string{"data": btn.Data},
			})
		}
		elements = append(elements, cardElement{
			Tag:     "action",
			Actions: actions,
		})
	}
	raw, err := json.Marshal(interactiveCard{
		Config:   cardConfig{WideScreenMode: true},
		Elements: elements,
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
		end := 0
		count := 0
		for index := range text {
			if count == maxRunes {
				break
			}
			end = index
			count++
		}
		_, size := utf8.DecodeRuneInString(text[end:])
		end += size
		cut := strings.LastIndex(text[:end], "\n")
		if cut >= 0 {
			end = cut + 1
		}
		parts = append(parts, text[:end])
		text = text[end:]
	}
	return parts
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
