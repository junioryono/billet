package images

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AN ARCHIVE IS INSTALLED ONLY WHEN ITS BYTES ARE THE PIN'S: served bytes that
// match land under their own name, and bytes that do not leave nothing behind.
func TestARunnerArchiveIsInstalledOnlyWhenItIsThePin(t *testing.T) {
	t.Parallel()

	body := []byte("the runner archive")
	sum := sha256.Sum256(body)
	want := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()

	if err := fetchRunnerArchive(t.Context(), srv.URL, dir, "good.tar.gz", want); err != nil {
		t.Fatalf("a matching archive: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(dir, "good.tar.gz")); err != nil || !bytes.Equal(got, body) {
		t.Errorf("the matching archive was not installed: %q, %v", got, err)
	}

	err := fetchRunnerArchive(t.Context(), srv.URL, dir, "bad.tar.gz", strings.Repeat("0", 64))
	if err == nil || !strings.Contains(err.Error(), "billet pins") {
		t.Errorf("an archive that is not the pin was accepted: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if e.Name() != "good.tar.gz" {
			t.Errorf("a refused fetch left %s behind", e.Name())
		}
	}
}
