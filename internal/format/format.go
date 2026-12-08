package format

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

var (
	linkRe   = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
	boldRe   = regexp.MustCompile(`\*\*(.+?)\*\*`)
	italicRe = regexp.MustCompile(`(^|[^*])\*([^\s*](?:[^*]*[^\s*])?)\*([^*]|$)`)
	numRe    = regexp.MustCompile(`^\d+\.\s+(.+)$`)
)

// MarkdownToTelegramHTML converts common LLM Markdown into Telegram Bot API HTML.
func MarkdownToTelegramHTML(md string) string {
	return renderMarkdown(md, false)
}

// MarkdownToEmailHTML renders subject and Markdown body into a styled, mobile-friendly HTML email.
func MarkdownToEmailHTML(subject, md string) string {
	bodyHTML := renderMarkdown(md, true)
	safeSubj := html.EscapeString(strings.TrimSpace(subject))
	return fmt.Sprintf(`<!DOCTYPE html>
<html>
<head><meta charset="UTF-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head>
<body style="margin:0;padding:24px;background:#f4f6f9;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#1f2937;">
  <div style="max-width:640px;margin:0 auto;background:#ffffff;border:1px solid #e5e7eb;border-radius:12px;overflow:hidden;">
    <div style="padding:18px 24px;background:#111827;color:#ffffff;">
      <div style="font-size:11px;letter-spacing:0.08em;text-transform:uppercase;color:#9ca3af;margin-bottom:4px;">Oplify Agent</div>
      <div style="font-size:18px;font-weight:600;line-height:1.3;">%s</div>
    </div>
    <div style="padding:22px 24px;font-size:15px;line-height:1.6;color:#1f2937;">
      %s
    </div>
    <div style="padding:12px 24px;background:#f9fafb;border-top:1px solid #e5e7eb;font-size:12px;color:#6b7280;">
      Sent automatically by Oplify Agent
    </div>
  </div>
</body>
</html>`, safeSubj, bodyHTML)
}

func renderMarkdown(md string, emailMode bool) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out strings.Builder
	var codeBuf strings.Builder
	inCode := false
	listTag := "" // "ul" or "ol" in email mode

	closeList := func() {
		if emailMode && listTag != "" {
			out.WriteString("</" + listTag + ">\n")
			listTag = ""
		}
	}

	for i, raw := range lines {
		trimmed := strings.TrimSpace(raw)

		if strings.HasPrefix(trimmed, "```") {
			closeList()
			if !inCode {
				inCode = true
				codeBuf.Reset()
			} else {
				writeCodeBlock(&out, codeBuf.String(), emailMode)
				inCode = false
			}
			continue
		}

		if inCode {
			if codeBuf.Len() > 0 {
				codeBuf.WriteByte('\n')
			}
			codeBuf.WriteString(raw)
			continue
		}

		if trimmed == "" {
			closeList()
			if !emailMode && out.Len() > 0 && i < len(lines)-1 {
				out.WriteByte('\n')
			}
			continue
		}

		// Headings (# .. ####)
		if level, heading, ok := parseHeading(trimmed); ok {
			closeList()
			inline := renderInline(heading, emailMode)
			if emailMode {
				size := "18px"
				if level >= 3 {
					size = "16px"
				}
				fmt.Fprintf(&out, `<h3 style="margin:16px 0 8px;font-size:%s;font-weight:600;color:#111827;">%s</h3>`+"\n", size, inline)
			} else {
				if out.Len() > 0 {
					out.WriteByte('\n')
				}
				out.WriteString("<b>" + inline + "</b>\n")
			}
			continue
		}

		// Blockquotes (> text)
		if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
			closeList()
			quote := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
			inline := renderInline(quote, emailMode)
			if emailMode {
				out.WriteString(`<blockquote style="margin:10px 0;padding:8px 14px;border-left:3px solid #6366f1;background:#f9fafb;color:#374151;">` + inline + "</blockquote>\n")
			} else {
				out.WriteString("<blockquote>" + inline + "</blockquote>\n")
			}
			continue
		}

		// Bullet list (- item or * item)
		if item, ok := parseBullet(trimmed); ok {
			inline := renderInline(item, emailMode)
			if emailMode {
				if listTag != "ul" {
					closeList()
					listTag = "ul"
					out.WriteString(`<ul style="margin:8px 0 12px;padding-left:20px;">` + "\n")
				}
				out.WriteString(`<li style="margin:4px 0;">` + inline + "</li>\n")
			} else {
				out.WriteString("• " + inline + "\n")
			}
			continue
		}

		// Numbered list (1. item)
		if m := numRe.FindStringSubmatch(trimmed); m != nil {
			inline := renderInline(m[1], emailMode)
			if emailMode {
				if listTag != "ol" {
					closeList()
					listTag = "ol"
					out.WriteString(`<ol style="margin:8px 0 12px;padding-left:20px;">` + "\n")
				}
				out.WriteString(`<li style="margin:4px 0;">` + inline + "</li>\n")
			} else {
				out.WriteString(renderInline(trimmed, false) + "\n")
			}
			continue
		}

		closeList()
		inline := renderInline(trimmed, emailMode)
		if emailMode {
			out.WriteString(`<p style="margin:0 0 12px;">` + inline + "</p>\n")
		} else {
			out.WriteString(inline + "\n")
		}
	}

	if inCode {
		writeCodeBlock(&out, codeBuf.String(), emailMode)
	}
	closeList()

	return strings.TrimSpace(out.String())
}

func writeCodeBlock(out *strings.Builder, code string, emailMode bool) {
	escaped := html.EscapeString(code)
	if emailMode {
		out.WriteString(`<pre style="margin:12px 0;padding:12px 14px;background:#f3f4f6;border:1px solid #e5e7eb;border-radius:8px;overflow-x:auto;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:13px;line-height:1.45;"><code>` + escaped + "</code></pre>\n")
	} else {
		out.WriteString("<pre><code>" + escaped + "</code></pre>\n")
	}
}

func parseHeading(line string) (int, string, bool) {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level >= len(line) || line[level] != ' ' {
		return 0, "", false
	}
	return level, strings.TrimSpace(line[level+1:]), true
}

func parseBullet(line string) (string, bool) {
	if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
		return strings.TrimSpace(line[2:]), true
	}
	return "", false
}

// renderInline splits text around `inline code` spans so Markdown rules never mutate code text.
func renderInline(s string, emailMode bool) string {
	parts := strings.Split(s, "`")
	if len(parts) == 1 {
		return formatPlainSpan(s, emailMode)
	}
	var sb strings.Builder
	for i, part := range parts {
		if i%2 == 1 && i < len(parts)-1 {
			esc := html.EscapeString(part)
			if emailMode {
				sb.WriteString(`<code style="padding:2px 5px;background:#f3f4f6;border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:13px;">` + esc + "</code>")
			} else {
				sb.WriteString("<code>" + esc + "</code>")
			}
			continue
		}
		if i%2 == 1 && i == len(parts)-1 {
			// Unclosed trailing backtick: treat literally.
			sb.WriteString("`" + formatPlainSpan(part, emailMode))
			continue
		}
		sb.WriteString(formatPlainSpan(part, emailMode))
	}
	return sb.String()
}

func formatPlainSpan(s string, emailMode bool) string {
	// Extract links first so URLs aren't mangled by bold/italic replacements.
	type placeholder struct {
		token string
		html  string
	}
	var links []placeholder
	idx := 0
	withPlaceholders := linkRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := linkRe.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		tok := fmt.Sprintf("\x00LINK%d\x00", idx)
		idx++
		label := html.EscapeString(sub[1])
		url := html.EscapeString(sub[2])
		aTag := fmt.Sprintf(`<a href="%s">%s</a>`, url, label)
		if emailMode {
			aTag = fmt.Sprintf(`<a href="%s" style="color:#2563eb;text-decoration:underline;">%s</a>`, url, label)
		}
		links = append(links, placeholder{token: tok, html: aTag})
		return tok
	})

	escaped := html.EscapeString(withPlaceholders)
	escaped = boldRe.ReplaceAllString(escaped, "<b>$1</b>")
	escaped = italicRe.ReplaceAllString(escaped, "${1}<i>${2}</i>${3}")

	for _, p := range links {
		escaped = strings.ReplaceAll(escaped, p.token, p.html)
	}
	return escaped
}
