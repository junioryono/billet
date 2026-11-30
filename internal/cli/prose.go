package cli

import "strings"

// WithArticle is a noun as a sentence names it: "an organization", "a
// repository". It reads the first letter only, which is right for every noun a
// command prints this way.
func WithArticle(noun string) string {
	if noun != "" && strings.ContainsRune("aeiouAEIOU", rune(noun[0])) {
		return "an " + noun
	}

	return "a " + noun
}
