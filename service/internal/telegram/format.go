package telegram

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

// What she writes is Markdown; Telegram takes a small set of HTML tags. These
// turn the common parts (headings, lists, bold, italics, code, links) into that
// set and leave the rest as text. Anything Telegram still refuses is resent as
// plain text, so the formatting never costs a message.

var (
	headingRe = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*\s*$`)
	bulletRe  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	ruleRe    = regexp.MustCompile(`^\s*([-*_])(\s*[-*_]){2,}\s*$`)
	// In order of precedence: code, a link, bold, italics.
	inlineRe = regexp.MustCompile("`([^`\n]+)`" +
		`|\[([^\]\n]+)\]\((https?://[^\s)]+)\)` +
		`|\*\*([^*\n]+?)\*\*|__([^_\n]+?)__` +
		`|\*([^*\s](?:[^*\n]*[^*\s])?)\*`)
)

// toHTML renders Markdown as Telegram HTML.
func toHTML(md string) string {
	var out []string
	var code []string
	inCode := false
	for line := range strings.SplitSeq(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if inCode {
				out = append(out, "<pre>"+html.EscapeString(strings.Join(code, "\n"))+"</pre>")
				code = nil
			}
			inCode = !inCode
			continue
		}
		if inCode {
			code = append(code, line)
			continue
		}
		switch {
		case ruleRe.MatchString(line):
			out = append(out, "──────")
		case headingRe.MatchString(line):
			out = append(out, "<b>"+inline(headingRe.FindStringSubmatch(line)[1])+"</b>")
		case bulletRe.MatchString(line):
			m := bulletRe.FindStringSubmatch(line)
			out = append(out, m[1]+"• "+inline(m[2]))
		default:
			out = append(out, inline(line))
		}
	}
	if inCode { // an unclosed block still shows as code
		out = append(out, "<pre>"+html.EscapeString(strings.Join(code, "\n"))+"</pre>")
	}
	return strings.Join(out, "\n")
}

// inline renders one line's inline Markdown, escaping everything else.
func inline(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range inlineRe.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(html.EscapeString(s[last:m[0]]))
		group := func(i int) string { return s[m[2*i]:m[2*i+1]] }
		switch {
		case m[2] >= 0:
			b.WriteString("<code>" + html.EscapeString(group(1)) + "</code>")
		case m[4] >= 0:
			b.WriteString(`<a href="` + html.EscapeString(group(3)) + `">` + html.EscapeString(group(2)) + "</a>")
		case m[8] >= 0:
			b.WriteString("<b>" + html.EscapeString(group(4)) + "</b>")
		case m[10] >= 0:
			b.WriteString("<b>" + html.EscapeString(group(5)) + "</b>")
		default:
			b.WriteString("<i>" + html.EscapeString(group(6)) + "</i>")
		}
		last = m[1]
	}
	b.WriteString(html.EscapeString(s[last:]))
	return b.String()
}

// split cuts Markdown into parts of at most limit characters. Paragraphs and
// code blocks stay whole when they fit; one too long on its own is cut at its
// lines (a code block is closed and reopened around each cut), and a line too
// long at its characters.
func split(md string, limit int) []string {
	md = strings.TrimSpace(md)
	if runeLen(md) <= limit {
		return []string{md}
	}
	var parts []string
	cur := ""
	add := func(piece string) {
		switch {
		case cur == "":
			cur = piece
		case runeLen(cur)+2+runeLen(piece) <= limit:
			cur += "\n\n" + piece
		default:
			parts = append(parts, cur)
			cur = piece
		}
	}
	for _, b := range blocks(md) {
		if runeLen(b) <= limit {
			add(b)
			continue
		}
		for _, piece := range cutBlock(b, limit) {
			add(piece)
		}
	}
	if cur != "" {
		parts = append(parts, cur)
	}
	return parts
}

const fence = "```"

// blocks are the paragraphs and code blocks of md, without the blank lines
// between them.
func blocks(md string) []string {
	var out, cur []string
	inCode := false
	for line := range strings.SplitSeq(md, "\n") {
		isFence := strings.HasPrefix(strings.TrimSpace(line), fence)
		switch {
		case inCode:
			cur = append(cur, line)
			if isFence {
				inCode = false
				out, cur = append(out, strings.Join(cur, "\n")), nil
			}
		case isFence:
			if len(cur) > 0 {
				out = append(out, strings.Join(cur, "\n"))
			}
			cur, inCode = []string{line}, true
		case strings.TrimSpace(line) == "":
			if len(cur) > 0 {
				out, cur = append(out, strings.Join(cur, "\n")), nil
			}
		default:
			cur = append(cur, line)
		}
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, "\n"))
	}
	return out
}

// cutBlock cuts one block that is longer than limit.
func cutBlock(b string, limit int) []string {
	lines := strings.Split(b, "\n")
	if !strings.HasPrefix(strings.TrimSpace(lines[0]), fence) {
		return packLines(lines, limit)
	}
	open := strings.TrimSpace(lines[0])
	inner := lines[1:]
	if n := len(inner); n > 0 && strings.HasPrefix(strings.TrimSpace(inner[n-1]), fence) {
		inner = inner[:n-1]
	}
	budget := max(limit-runeLen(open)-len(fence)-2, 1)
	var out []string
	for _, chunk := range packLines(inner, budget) {
		out = append(out, open+"\n"+chunk+"\n"+fence)
	}
	return out
}

// packLines joins lines into chunks of at most limit characters.
func packLines(lines []string, limit int) []string {
	var out []string
	cur, size := []string{}, 0
	for _, line := range lines {
		for runeLen(line) > limit {
			if len(cur) > 0 {
				out, cur, size = append(out, strings.Join(cur, "\n")), nil, 0
			}
			r := []rune(line)
			out = append(out, string(r[:limit]))
			line = string(r[limit:])
		}
		n := runeLen(line)
		if len(cur) > 0 && size+1+n > limit {
			out, cur, size = append(out, strings.Join(cur, "\n")), nil, 0
		}
		if len(cur) > 0 {
			size++
		}
		cur, size = append(cur, line), size+n
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, "\n"))
	}
	return out
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }
