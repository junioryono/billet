package browser

import "time"

// ViewMode is what a live view's token opens: the session's frames alone, or its
// frames and the input of whoever holds it.
type ViewMode string

// The live view's modes.
const (
	// ViewWatch shows the session's frames, and nothing a viewer sends is taken.
	ViewWatch ViewMode = "view"
	// ViewInput shows them and takes the pointer, keys and text of the viewer holding
	// input, as a person signing in needs.
	ViewInput ViewMode = "input"
)

// Valid reports whether m is a mode billet knows.
func (m ViewMode) Valid() bool { return m == ViewWatch || m == ViewInput }

// The bounds of a live view's token: how long one may be minted to open views for,
// and how many of a session's may open one at once.
const (
	MinViewTTL       = 30 * time.Second
	DefaultViewTTL   = 10 * time.Minute
	MaxViewTTL       = time.Hour
	MaxStandingViews = 16
	// MaxSessionViews is every token one session holds, whatever its state: an expired
	// one is kept until its session ends, since a view it opened may still be open.
	MaxSessionViews = 256
)

// LiveView is a live view's token as the ledger holds it, never the token itself: one
// session's, its application's, minted by one key for one mode. Its expiry bounds when
// it may open a view; a view already open ends with its revocation, its key's, or its
// session's end.
type LiveView struct {
	ID, SessionID, ApplicationID, KeyID string
	Mode                                ViewMode
	CreatedAt, ExpiresAt, RevokedAt     time.Time
	RevokedBy                           string
}

// OpensAt reports whether the token may open a view at now.
func (v *LiveView) OpensAt(now time.Time) bool {
	return v.RevokedAt.IsZero() && now.Before(v.ExpiresAt)
}
