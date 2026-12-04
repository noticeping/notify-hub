package telegram

import (
	"html"
	"strings"
	"unicode/utf8"

	"notify-hub/internal/channel"
)

const (
	maxSingleLen = 3800
	maxSplitLen  = 12000
	summaryLen   = 1500
)

func renderHTML(msg channel.OutboundMessage) string {
	if msg.HTML != "" {
		return msg.HTML
	}
	return html.EscapeString(msg.Text)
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
