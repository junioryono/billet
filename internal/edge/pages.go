package edge

import (
	"bytes"
	"html/template"
	"net/http"

	"github.com/junioryono/billet/internal/api"
)

// The few pages the authorisation server shows a person: what a client asks, a
// device code to enter and confirm, and why something was refused. Plain HTML,
// no script and no style from anywhere, so the policy below allows nothing but
// posting their own forms.

// pageData is one page's content; its name picks the template.
type pageData interface{ name() string }

type field struct{ Name, Value string }

type consentPage struct {
	Person, Client, Origin, Resource, Scope string
	CLI                                     bool
	Fields                                  []field
}

func (consentPage) name() string { return "consent" }

type deviceEntryPage struct{ Person, UserCode, FormToken string }

func (deviceEntryPage) name() string { return "device-entry" }

type deviceConfirmPage struct{ Person, UserCode, Address, AskedAt, Resource, FormToken string }

func (deviceConfirmPage) name() string { return "device-confirm" }

type errorPage struct{ Title, Words string }

func (errorPage) name() string { return "error" }

type donePage struct{ Title, Words string }

func (donePage) name() string { return "done" }

var pages = template.Must(template.New("pages").Parse(`
{{define "head"}}<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.}} · billet</title></head><body>{{end}}
{{define "foot"}}</body></html>{{end}}

{{define "consent"}}{{template "head" "Approve a client"}}
<h1>Approve a client?</h1>
<p>You are signed in as <strong>{{.Person}}</strong>.</p>
{{if .CLI}}<p><strong>billet's command line</strong> asks to act on your workspaces on this control plane.</p>
{{else}}<p>A client that calls itself <strong>{{.Client}}</strong> asks to act on your workspaces on this control plane. That name is the client's own claim; what this control plane knows is where the approval goes:</p>
<p><code>{{.Origin}}</code></p>{{end}}
<p>It may list, create, fork, suspend, resume and remove <em>your</em> workspaces ({{.Scope}}), through <code>{{.Resource}}</code>, until you or an operator revoke it. Approve only a client you just started yourself.</p>
<form method="post" action="/oauth/authorize">
{{range .Fields}}<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{end}}<button type="submit" name="decision" value="approve">Approve</button>
<button type="submit" name="decision" value="deny">Deny</button>
</form>
{{template "foot"}}{{end}}

{{define "device-entry"}}{{template "head" "Sign in a command"}}
<h1>Sign in billet's command line</h1>
<p>You are signed in as <strong>{{.Person}}</strong>. Enter the code the command printed.</p>
<form method="post" action="/oauth/device">
<input type="hidden" name="step" value="lookup">
<input type="hidden" name="form_token" value="{{.FormToken}}">
<input type="text" name="user_code" value="{{.UserCode}}" autocomplete="off" autocapitalize="characters" spellcheck="false" maxlength="9" required>
<button type="submit">Continue</button>
</form>
{{template "foot"}}{{end}}

{{define "device-confirm"}}{{template "head" "Confirm a sign-in"}}
<h1>Approve this sign-in?</h1>
<p>You are signed in as <strong>{{.Person}}</strong>.</p>
<p><strong>billet's command line</strong> asked to act on your workspaces, through <code>{{.Resource}}</code>:</p>
<ul><li>code <strong>{{.UserCode}}</strong></li><li>from address <code>{{.Address}}</code>, as this control plane saw it (a proxy's, if one is in front of it)</li><li>at {{.AskedAt}}</li></ul>
<p><strong>Approve only a code you started yourself, just now.</strong> Somebody who sends you a code is asking for your workspaces.</p>
<form method="post" action="/oauth/device">
<input type="hidden" name="user_code" value="{{.UserCode}}">
<input type="hidden" name="form_token" value="{{.FormToken}}">
<button type="submit" name="decision" value="approve">Approve</button>
<button type="submit" name="decision" value="deny">Deny</button>
</form>
{{template "foot"}}{{end}}

{{define "error"}}{{template "head" .Title}}<h1>{{.Title}}</h1><p>{{.Words}}.</p>{{template "foot"}}{{end}}

{{define "done"}}{{template "head" .Title}}<h1>{{.Title}}</h1><p>{{.Words}}</p>{{template "foot"}}{{end}}
`))

// page writes one page. formTo is an origin besides this one its form may post
// on to, as a consent page's approval is a redirect to the client: a browser
// holds a form's redirect to form-action too.
func (s *Server) page(w http.ResponseWriter, status int, formTo string, data pageData) {
	var buf bytes.Buffer
	if err := pages.ExecuteTemplate(&buf, data.name(), data); err != nil {
		api.WriteError(w, http.StatusInternalServerError, api.CodeUnavailable, "the page could not be written")

		return
	}

	action := "'self'"
	if formTo != "" {
		action += " " + formTo
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; form-action "+action+
		"; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)

	// html/template ESCAPED EVERY VALUE in its context; a write that fails is a
	// connection that has gone, with nobody to tell.
	if _, err := w.Write(buf.Bytes()); err != nil {
		_ = err
	}
}
