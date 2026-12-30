// Package vulncitest is a deliberately vulnerable fixture that checks whether
// the vulnerability CI detects problems. DO NOT MERGE.
//
// Nothing in air imports this package, so none of it is in the air binary.
package vulncitest

import (
	"net/http"
	"os"

	"golang.org/x/text/language"
)

// ParseLanguages makes CVE-2022-32149 (GO-2022-1059) in golang.org/x/text
// v0.3.7 reachable for govulncheck.
func ParseLanguages(header string) error {
	_, _, err := language.ParseAcceptLanguage(header)
	return err
}

// ServeFile is a path traversal for CodeQL (go/path-injection). It is never
// registered with a server.
func ServeFile(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(r.URL.Query().Get("file"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(data)
}
