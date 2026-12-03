-- migration 115: application embed origins
--
-- THE SITES THAT MAY FRAME AN APPLICATION'S LIVE VIEW (#1026, ADR-050). The edge serves
-- a browser session's viewer page to anyone, since its one credential is the token a
-- viewer hands it afterwards; which sites may put that page in a frame is the page's
-- Content-Security-Policy frame-ancestors, and this column is what it names: the
-- application's origins, each an https origin written exactly, space-separated and
-- sorted, closed in Go (application.ParseEmbedOrigins) rather than by a CHECK, for the
-- reason migration 35 gives. Empty, the default and every application's before this
-- migration, frames nowhere. An operator sets it (`billet applications embed`), and so
-- does the application itself with a key carrying browser:embed; each change is an
-- application_events row written in the same transaction. A removed application's
-- origins are kept with its row and frame nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE applications ADD COLUMN embed_origins TEXT NOT NULL DEFAULT ''
-- +billet:end
