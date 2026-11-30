package cli

import "testing"

func TestWithArticle(t *testing.T) {
	t.Parallel()

	for noun, want := range map[string]string{
		"organization": "an organization",
		"repository":   "a repository",
		"":             "a ",
	} {
		if got := WithArticle(noun); got != want {
			t.Errorf("WithArticle(%q) = %q, want %q", noun, got, want)
		}
	}
}
