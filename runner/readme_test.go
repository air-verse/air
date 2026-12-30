package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	readmeHeading    = regexp.MustCompile(`^(#{1,6}) +(.+?) *$`)
	readmeAnchorLink = regexp.MustCompile(`\]\(#([^)]+)\)`)
	// GitHub drops everything but letters, marks, digits, "_", "-" and spaces.
	readmeAnchorDrop = regexp.MustCompile(`[^\p{L}\p{M}\p{N}_\- ]`)
)

// parseReadme returns the heading levels in order, the anchors the headings
// produce, and the anchors that links point to. Fenced code is skipped.
func parseReadme(t *testing.T, name string) (levels []int, anchors map[string]bool, links []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", name))
	require.NoError(t, err)

	anchors = map[string]bool{}
	inFence := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := readmeHeading.FindStringSubmatch(line); m != nil {
			levels = append(levels, len(m[1]))
			anchor := readmeAnchorDrop.ReplaceAllString(strings.ToLower(m[2]), "")
			anchors[strings.ReplaceAll(anchor, " ", "-")] = true
		}
		for _, m := range readmeAnchorLink.FindAllStringSubmatch(line, -1) {
			links = append(links, m[1])
		}
	}
	require.False(t, inFence, "%s has an unclosed code fence", name)
	return levels, anchors, links
}

// TestReadmeTranslationsMatch enforces the "Translated READMEs" rules in
// AGENTS.md that do not need a reader of the language.
func TestReadmeTranslationsMatch(t *testing.T) {
	t.Parallel()

	want, _, _ := parseReadme(t, "README.md")
	require.NotEmpty(t, want)

	for _, name := range []string{"README.md", "README-zh_cn.md", "README-zh_tw.md", "README-ja.md"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			levels, anchors, links := parseReadme(t, name)
			assert.Equal(t, want, levels,
				"heading levels differ from README.md: mirror the section change in every translation")
			for _, link := range links {
				assert.True(t, anchors[link],
					"link #%s has no matching heading: update the table of contents", link)
			}
		})
	}
}
