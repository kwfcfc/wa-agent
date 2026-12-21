// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"fmt"
	"regexp"
	"strings"
)

// WhatsApp formatting is not Markdown: *bold*, _italic_, ~strike~,
// ```mono```, `code`, "> quote", "- list", "1. list". Headings, links,
// images, tables and rules have no equivalent. LLMs answer in Markdown,
// so replies are converted before sending.

var (
	reFence   = regexp.MustCompile("(?s)```[a-zA-Z0-9_+.-]*\\n?(.*?)```")
	reInline  = regexp.MustCompile("`[^`\\n]+`")
	reHeading = regexp.MustCompile(
		`(?m)^[ \t]{0,3}#{1,6}[ \t]+(.+?)[ \t]*#*[ \t]*$`,
	)
	reImage     = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)[^)]*\)`)
	reLink      = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)[^)]*\)`)
	reBoldStar  = regexp.MustCompile(`\*\*([^\n*][^\n]*?)\*\*`)
	reBoldUnder = regexp.MustCompile(`__([^\n_][^\n]*?)__`)
	reItalic    = regexp.MustCompile(`(^|[^\w*])\*([^\s*][^\n*]*?)\*([^\w*]|$)`)
	reStrike    = regexp.MustCompile(`~~([^\n~]+?)~~`)
	reBullet    = regexp.MustCompile(`(?m)^([ \t]*)[*+][ \t]+`)
	reRule      = regexp.MustCompile(`(?m)^[ \t]{0,3}([-*_][ \t]*){3,}$`)
)

const boldMark = "\x01"

// MarkdownToWhatsApp converts common Markdown to WhatsApp formatting while
// leaving code spans and fenced blocks untouched.
func MarkdownToWhatsApp(s string) string {
	var protected []string
	protect := func(v string) string {
		protected = append(protected, v)
		return fmt.Sprintf("\x00%d\x00", len(protected)-1)
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reFence.ReplaceAllStringFunc(s, func(m string) string {
		body := reFence.FindStringSubmatch(m)[1]
		return protect("```" + strings.TrimRight(body, "\n") + "```")
	})
	s = reInline.ReplaceAllStringFunc(s, protect)

	s = reRule.ReplaceAllString(s, "")
	s = reBullet.ReplaceAllString(s, "$1- ")
	s = reHeading.ReplaceAllString(s, boldMark+"$1"+boldMark)
	s = reImage.ReplaceAllString(s, "$1 ($2)")
	s = reLink.ReplaceAllStringFunc(s, func(m string) string {
		sub := reLink.FindStringSubmatch(m)
		if sub[1] == sub[2] {
			return sub[2]
		}
		return sub[1] + " (" + sub[2] + ")"
	})
	s = reBoldStar.ReplaceAllString(s, boldMark+"$1"+boldMark)
	s = reBoldUnder.ReplaceAllString(s, boldMark+"$1"+boldMark)
	for i := 0; i < 2; i++ { // adjacent matches share a boundary character
		s = reItalic.ReplaceAllString(s, "${1}_${2}_${3}")
	}
	s = reStrike.ReplaceAllString(s, "~$1~")
	s = strings.ReplaceAll(s, boldMark+boldMark, "")
	s = strings.ReplaceAll(s, boldMark, "*")

	for i := len(protected) - 1; i >= 0; i-- {
		s = strings.ReplaceAll(s, fmt.Sprintf("\x00%d\x00", i), protected[i])
	}
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(s)
}

// SplitText splits s into chunks of at most max characters, preferring
// paragraph, line, sentence and word boundaries. A chunk that would cut a
// ``` block closes it and the next chunk reopens it.
func SplitText(s string, max int) []string {
	if max <= 0 {
		max = SplitTextRunes
	}
	const fence = "```"
	budget := max - 4 // room to close/reopen a fence
	var out []string
	r := []rune(strings.TrimSpace(s))
	reopen := false
	for len(r) > 0 {
		prefix := ""
		if reopen {
			prefix = fence + "\n"
		}
		room := budget - len([]rune(prefix))
		if len(r) <= room {
			chunk := prefix + string(r)
			if reopen && strings.Count(chunk, fence)%2 == 1 {
				chunk += fence
			}
			out = append(out, chunk)
			break
		}
		cut := bestCut(r[:room])
		chunk := prefix + strings.TrimRight(string(r[:cut]), " \n")
		reopen = strings.Count(chunk, fence)%2 == 1
		if reopen {
			chunk += "\n" + fence
		}
		out = append(out, chunk)
		r = []rune(strings.TrimLeft(string(r[cut:]), " \n"))
	}
	return out
}

func bestCut(r []rune) int {
	s := string(r)
	minCut := len(r) / 2
	seps := []string{
		"\n\n", "\n", "。", ". ", "！", "? ", "？", "；", "; ", "，", ", ", " ",
	}
	for _, sep := range seps {
		if i := strings.LastIndex(s, sep); i >= 0 {
			cut := len([]rune(s[:i+len(sep)]))
			if cut >= minCut {
				return cut
			}
		}
	}
	return len(r)
}

// truncateRunes cuts s to n characters and returns the rest.
func truncateRunes(s string, n int) (head, rest string) {
	r := []rune(s)
	if len(r) <= n {
		return s, ""
	}
	return string(r[:n]), string(r[n:])
}
