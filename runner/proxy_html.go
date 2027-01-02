package runner

import "strings"

// The kinds of content that lastBodyCloseIndex can be in. In SVG and MathML,
// rawTextTags are ordinary elements that may be self-closing.
const (
	htmlContent uint64 = iota
	svgContent
	mathContent

	contentBits = 2
	contentMask = 1<<contentBits - 1
)

var (
	// rawTextTags are the elements whose content is text rather than markup.
	rawTextTags = []string{
		"script", "style", "textarea", "title", "iframe", "noembed", "noframes", "noscript", "xmp",
	}
	// htmlIslands are the SVG elements that contain HTML again.
	htmlIslands = []string{"title", "desc", "foreignObject"}
	// breakoutTags are the HTML elements that end unclosed foreign content.
	breakoutTags = []string{
		"b", "big", "blockquote", "body", "br", "center", "code", "dd", "div", "dl", "dt",
		"em", "embed", "h1", "h2", "h3", "h4", "h5", "h6", "head", "hr", "i", "img", "li",
		"listing", "menu", "meta", "nobr", "ol", "p", "pre", "ruby", "s", "small", "span",
		"strong", "strike", "sub", "sup", "table", "tt", "u", "ul", "var",
	}
)

// lastBodyCloseIndex returns the index of the last closing body tag in page,
// or -1 if there is none. Like a browser, it ignores tags that are only text,
// such as those in comments, scripts and attribute values.
//
// It reads the page once from start to end and does not allocate. The helpers
// return -1 for a construct that is never closed: the browser takes the rest of
// the page as part of it, so the scan stops there.
func lastBodyCloseIndex(page string) int {
	last := -1
	// nesting is a stack of content kinds, innermost in the lowest bits. It is 0
	// outside of SVG and MathML.
	var nesting uint64
	for i := 0; i >= 0; {
		i = indexAfter(page, i, "<")
		if i < 0 {
			break
		}
		start := i - 1
		content := nesting & contentMask
		name, closing := tagName(page[i:])
		if name == "" {
			i = skipNonTag(page, i, nesting != 0)
			continue
		}
		i += len(name)
		if closing {
			i++
		}
		var selfClosing bool
		i, selfClosing = tagEnd(page, i)
		if i < 0 {
			break
		}

		if closing {
			switch {
			case isOneOf(name, "body"):
				last = start
			case content == svgContent && isOneOf(name, "svg"),
				content == mathContent && isOneOf(name, "math"),
				content == htmlContent && isOneOf(name, htmlIslands...):
				nesting >>= contentBits
			}
			continue
		}
		switch {
		case content == htmlContent && isOneOf(name, rawTextTags...):
			i = rawTextEnd(page, i, name)
		case content != htmlContent && isOneOf(name, breakoutTags...):
			for nesting&contentMask != htmlContent {
				nesting >>= contentBits
			}
		case selfClosing:
		case isOneOf(name, "svg"):
			nesting = nesting<<contentBits | svgContent
		case isOneOf(name, "math"):
			nesting = nesting<<contentBits | mathContent
		case content == svgContent && isOneOf(name, htmlIslands...):
			nesting <<= contentBits
		}
	}
	return last
}

// tagName returns the name of the tag whose "<" comes right before s, or "" if
// no tag starts there.
func tagName(s string) (name string, closing bool) {
	s, closing = strings.CutPrefix(s, "/")
	if s == "" || (s[0]|0x20) < 'a' || (s[0]|0x20) > 'z' {
		return "", closing
	}
	end := 1
	for end < len(s) && !isSpace(s[end]) && s[end] != '/' && s[end] != '>' {
		end++
	}
	return s[:end], closing
}

// isOneOf compares lengths first because EqualFold also folds non-ASCII
// letters, which HTML does not.
func isOneOf(name string, tags ...string) bool {
	for _, tag := range tags {
		if len(name) == len(tag) && strings.EqualFold(name, tag) {
			return true
		}
	}
	return false
}

// skipNonTag returns the index after the comment or declaration whose "<" comes
// right before i, or i itself if the "<" is only text. Only SVG and MathML have
// CDATA sections.
func skipNonTag(page string, i int, cdata bool) int {
	rest := page[i:]
	switch {
	case strings.HasPrefix(rest, "!--"):
		return commentEnd(page, i+len("!--"))
	case cdata && strings.HasPrefix(rest, "![CDATA["):
		return indexAfter(page, i, "]]>")
	case strings.HasPrefix(rest, "!"), strings.HasPrefix(rest, "?"), strings.HasPrefix(rest, "/"):
		return indexAfter(page, i, ">")
	}
	return i
}

// commentEnd returns the index after the comment whose text starts at i.
func commentEnd(page string, i int) int {
	for _, empty := range []string{">", "->"} {
		if strings.HasPrefix(page[i:], empty) {
			return i + len(empty)
		}
	}
	for {
		i = indexAfter(page, i, "--")
		if i < 0 {
			return -1
		}
		for _, end := range []string{">", "!>"} {
			if strings.HasPrefix(page[i:], end) {
				return i + len(end)
			}
		}
		i-- // the second dash may start the real end, as in "--->"
	}
}

// tagEnd returns the index after the tag whose name ends at i. A ">" in a quoted
// attribute value does not end the tag.
func tagEnd(page string, i int) (end int, selfClosing bool) {
	for i < len(page) {
		switch c := page[i]; {
		case c == '>':
			return i + 1, selfClosing
		case c == '/' || isSpace(c):
			selfClosing = c == '/'
			i++
			continue
		}
		selfClosing = false
		i++ // an attribute name may start with "="
		for i < len(page) && !isSpace(page[i]) && page[i] != '/' && page[i] != '>' && page[i] != '=' {
			i++
		}
		i = skipSpace(page, i)
		if i == len(page) || page[i] != '=' {
			continue
		}
		i = skipSpace(page, i+1)
		if i < len(page) && (page[i] == '"' || page[i] == '\'') {
			if i = indexAfter(page, i+1, page[i:i+1]); i < 0 {
				return -1, false
			}
			continue
		}
		for i < len(page) && !isSpace(page[i]) && page[i] != '>' {
			i++
		}
	}
	return -1, false
}

// rawTextEnd returns the index after the closing tag of the raw text element
// name, whose content starts at i.
func rawTextEnd(page string, i int, name string) int {
	for {
		i = indexAfter(page, i, "</")
		if i < 0 {
			return -1
		}
		end := i + len(name)
		if end < len(page) && isOneOf(page[i:end], name) &&
			(isSpace(page[end]) || page[end] == '/' || page[end] == '>') {
			i, _ = tagEnd(page, end)
			return i
		}
	}
}

// indexAfter returns the index after the next sep in page at or after i.
func indexAfter(page string, i int, sep string) int {
	n := strings.Index(page[i:], sep)
	if n < 0 {
		return -1
	}
	return i + n + len(sep)
}

func skipSpace(page string, i int) int {
	for i < len(page) && isSpace(page[i]) {
		i++
	}
	return i
}

// isSpace reports whether c is whitespace in HTML.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}
