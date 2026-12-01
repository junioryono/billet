package guestbrowser

import (
	"strings"
	"testing"
)

// WHAT THE PAGE SAYS OF ITS FIELD IS HELD TO THE VOCABULARIES, and anything else is
// reported empty.
func TestTheFocusedFieldIsHeldToItsVocabularies(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		payload string
		want    Focus
	}{
		"a password field": {`{"tag":"input","type":"password","inputmode":"","autocomplete":"current-password"}`,
			Focus{Tag: "input", Type: "password", Autocomplete: "current-password"}},
		"a one-time code": {`{"tag":"INPUT","type":"Text","inputmode":"Numeric","autocomplete":"one-time-code"}`,
			Focus{Tag: "input", Type: "text", InputMode: "numeric", Autocomplete: "one-time-code"}},
		"a section the page named": {`{"tag":"input","type":"email","autocomplete":"section-<b>x</b> shipping email email"}`,
			Focus{Tag: "input", Type: "email", Autocomplete: "shipping email"}},
		"an unknown type is text": {`{"tag":"input","type":"<script>","inputmode":"x"}`,
			Focus{Tag: "input", Type: "text"}},
		"a textarea":         {`{"tag":"textarea","type":"password"}`, Focus{Tag: "textarea"}},
		"an editable region": {`{"tag":"contenteditable","inputmode":"email"}`, Focus{Tag: "contenteditable", InputMode: "email"}},
		"nothing focused":    {`{}`, Focus{}},
		"a tag there is not": {`{"tag":"select","type":"text"}`, Focus{}},
		"not JSON":           {`password`, Focus{}},
		"past the bound": {`{"tag":"input","type":"text","autocomplete":"` + strings.Repeat("email ", maxFocusPayload) + `"}`,
			Focus{}},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := parseFocus(c.payload); got != c.want {
				t.Errorf("parseFocus = %+v, want %+v", got, c.want)
			}
		})
	}
}

// THE REPORTER READS ATTRIBUTES, NEVER A VALUE.
func TestTheFocusReporterReadsAttributesAlone(t *testing.T) {
	t.Parallel()

	if strings.Contains(focusExpression, ".value") || strings.Contains(focusExpression, "innerText") ||
		strings.Contains(focusExpression, "textContent") {
		t.Error("the focus reporter reads what a field holds")
	}
}
