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
	return renderMarkdownHTML(msg.Text)
}

func renderMarkdownHTML(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	var out strings.Builder
	var plain []string
	flushPlain := func() {
		if len(plain) == 0 {
			return
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(renderInlineMarkdown(strings.Join(plain, "\n")))
		plain = plain[:0]
	}

	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "```") {
			end := -1
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == "```" {
					end = j
					break
				}
			}
			if end > i {
				flushPlain()
				if out.Len() > 0 {
					out.WriteByte('\n')
				}
				code := strings.Join(lines[i+1:end], "\n")
				out.WriteString("<pre><code>")
				out.WriteString(html.EscapeString(code))
				out.WriteString("</code></pre>")
				i = end
				continue
			}
		}
		plain = append(plain, lines[i])
	}
	flushPlain()
	return out.String()
}

func renderInlineMarkdown(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = renderInlineLine(line)
	}
	return strings.Join(lines, "\n")
}

func renderInlineLine(line string) string {
	var out strings.Builder
	rest := line
	for len(rest) > 0 {
		open := strings.IndexByte(rest, '`')
		if open < 0 {
			out.WriteString(renderBoldSegment(rest))
			break
		}
		afterOpen := rest[open+1:]
		closeIdx := strings.IndexByte(afterOpen, '`')
		if closeIdx <= 0 {
			out.WriteString(renderBoldSegment(rest[:open+1]))
			rest = afterOpen
			continue
		}
		out.WriteString(renderBoldSegment(rest[:open]))
		out.WriteString("<code>")
		out.WriteString(html.EscapeString(afterOpen[:closeIdx]))
		out.WriteString("</code>")
		rest = afterOpen[closeIdx+1:]
	}
	return out.String()
}

func renderBoldSegment(segment string) string {
	var out strings.Builder
	rest := segment
	for len(rest) > 0 {
		open := strings.Index(rest, "**")
		if open < 0 {
			out.WriteString(html.EscapeString(rest))
			break
		}
		afterOpen := rest[open+2:]
		closeIdx := strings.Index(afterOpen, "**")
		if closeIdx <= 0 {
			out.WriteString(html.EscapeString(rest[:open+2]))
			rest = afterOpen
			continue
		}
		out.WriteString(html.EscapeString(rest[:open]))
		out.WriteString("<b>")
		out.WriteString(html.EscapeString(afterOpen[:closeIdx]))
		out.WriteString("</b>")
		rest = afterOpen[closeIdx+2:]
	}
	return out.String()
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
