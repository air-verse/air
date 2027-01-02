package runner

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestLastBodyCloseIndex(t *testing.T) {
	// The script belongs between before and after.
	for _, tt := range []struct {
		name, before, after string
	}{
		{"uppercase tag in trailing comment", "<body>x", "</body><!-- </BODY> -->"},
		{"lowercase tag in trailing comment", "<BODY>x", "</BODY><!-- </body> -->"},
		{"tag in multiline comment", "<body>x", "</body>\n<!--\n</body>\n-->"},
		{"empty comments", "<body><!--><!--->x", "</body><!-- -->"},
		{"comment opener in script", `<body><script>s = "<!--"</script>x`, "</body><!-- -->"},
		{"comment opener in attribute", `<body><p title="<!--" id='<!--'>x</p>`, "</body><!-- -->"},
		{"comment opener in textarea", "<body><textarea><!--</textarea>x", "</body><!-- -->"},
		{"tag in trailing script", "<body>x", `</body><script type="a>b">s = "</BODY>"</script >`},
		{"tag in trailing style", "<body>x", "</body><STYLE>/* </body> */</STYLE>"},
		{"tag in attribute", "<body>x", `</body><p title = "</BODY>">`},
		{"stray quote in tag", "<body><p don't>x", "</body><p don't>"},
		{"custom element", "<body><script-x>x", "</body><script></script>"},
		{"self-closing SVG title", "<body><svg><title/></svg>x", "</body>"},
		{"title in trailing comment after SVG title", "<body><svg><title/></svg>", "</body><!-- </title> </BODY> -->"},
		{"SVG title with text", "<body><svg><title>x</title><style/></svg>", "</body><!-- </style> </body> -->"},
		{"HTML in SVG", "<body><svg><foreignObject><script>'<!--'</script></foreignObject><title/></svg>", "</body><!-- -->"},
		{"nested SVG", "<body><svg><svg></svg><title/></svg>", "</body><!-- </title></body> -->"},
		{"CDATA in SVG", "<body><svg><style><![CDATA[a > b </body>]]></style></svg>", "</body><!-- -->"},
		{"MathML", "<body><math><title/></math><script>'<!--'</script>", "</body><!-- -->"},
		{"self-closing SVG", "<body><svg/><script>'<!--'</script>", "</body><!-- -->"},
		{"unclosed SVG", "<body><svg><g><p><script>'<!--'</script>", "</body><!-- -->"},
		{"slash in unquoted attribute", "<body><svg a=b/><title/></svg>", "</body><!-- </title></body> -->"},
		{"other end tag in script", "<body><script>'</b></scripts>'</script>", "</body>"},
		{"doctype and text", "<!doctype html><?x?></ x><body>1 < 2", "</body>"},
		{"dashes at comment end", "<body>", "</body><!-- </body> ---><!-- </body> --!>"},
		{"attribute in closing tag", "<body>", "</body a>"},
		{"last of several tags", "<body>x</body>y", "</body>"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, len(tt.before), lastBodyCloseIndex(tt.before+tt.after))
		})
	}

	// The browser takes everything after an unclosed construct as part of it.
	for _, page := range []string{
		"", "<body>x", "</bodyguard>", "</body", "</body a", `</body a="`, "<body>x<!-- </body> -->",
		"<body><!-- x</body>", "<body><script>x</body>", "<body></",
	} {
		assert.Equal(t, -1, lastBodyCloseIndex(page), page)
	}
}

// scanPages returns pages of about size bytes that are slow to scan for an
// implementation that looks ahead to the end of the page more than once.
func scanPages(size int) map[string]string {
	pages := map[string]string{}
	for name, unit := range map[string]string{
		"table rows":           `<tr class="a b"><td><a href="/x?a=b">link</a></td></tr>`,
		"br":                   "<br>",
		"SVG titles":           "<svg><title/></svg>",
		"unclosed SVG":         "<svg>",
		"unclosed comments":    "<p>x</p><!-- ",
		"unclosed titles":      "<title>",
		"unclosed attributes":  `<a b="`,
		"dashes":               "<!--" + strings.Repeat("-", 60),
		"closing tag openings": "<script></",
		"less-than signs":      "<",
	} {
		pages[name] = "<body>" + strings.Repeat(unit, size/len(unit)) + "</body>"
	}
	return pages
}

// The limit is far above the few milliseconds that one pass takes, and far
// below the minutes that a quadratic scan needs.
func TestLastBodyCloseIndexIsLinear(t *testing.T) {
	for name, page := range scanPages(1 << 20) {
		start := time.Now()
		lastBodyCloseIndex(page)
		assert.Less(t, time.Since(start), 5*time.Second, name)
	}
	for name, page := range scanPages(4 << 10) {
		allocs := testing.AllocsPerRun(100, func() { lastBodyCloseIndex(page) })
		assert.Zero(t, allocs, name)
	}
}

func BenchmarkLastBodyCloseIndex(b *testing.B) {
	for name, page := range scanPages(1 << 20) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(page)))
			for b.Loop() {
				lastBodyCloseIndex(page)
			}
		})
	}
}
