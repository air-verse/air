//go:build e2e

package e2e

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Each rebuild must replace the running binary. On Windows this catches
// "access denied" when the old .exe is still locked.
func TestRepeatedRebuilds(t *testing.T) {
	t.Parallel()
	dir, url, air := startHTTPApp(t)
	main := filepath.Join(dir, "main.go")

	for i := 2; i <= 4; i++ {
		prev, next := "v"+strconv.Itoa(i-1), "v"+strconv.Itoa(i)
		replaceInFile(t, main, `"`+prev+`"`, `"`+next+`"`)
		waitForBody(t, url, next)
	}

	out := strings.ToLower(air.out.String())
	assert.NotContains(t, out, "access is denied")
	assert.NotContains(t, out, "failed to run")
}
