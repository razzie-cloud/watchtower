package eligibility

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPrivateEligibility(t *testing.T) {
	owner := uuid.New()
	token := strings.Repeat("12", 32)
	tokenFile := filepath.Join(t.TempDir(), "eligibility.token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		status  int
		allowed bool
		wantErr bool
	}{
		{name: "eligible", status: http.StatusNoContent, allowed: true},
		{name: "ineligible", status: http.StatusForbidden},
		{name: "wrong service token", status: http.StatusUnauthorized, wantErr: true},
		{name: "redirect", status: http.StatusTemporaryRedirect, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != endpoint {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var body struct{ Owner uuid.UUID }
				if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Cookie") != "" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body.Owner != owner {
					t.Error("unexpected eligibility credentials or body")
				}
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			client, err := New(server.URL, tokenFile)
			if err != nil {
				t.Fatal(err)
			}
			allowed, err := client.Check(t.Context(), owner)
			if allowed != tc.allowed || (err != nil) != tc.wantErr {
				t.Fatalf("allowed=%v, err=%v", allowed, err)
			}
		})
	}
}
