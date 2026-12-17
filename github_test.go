package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/actions/scaleset"
)

func TestAllowsPublic(t *testing.T) {
	// Page 1 is full of other groups, so the ones asked about are on page 2.
	page2 := []map[string]any{
		{"name": "bcvk", "allows_public_repositories": false},
		{"name": "open", "allows_public_repositories": true},
		{"name": "unset"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get("Authorization") != "Bearer app-jwt" || !strings.Contains(string(body), `"organization_self_hosted_runners": "read"`) {
				http.Error(w, "bad token request", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"token": "installation"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/orgs/example-org/actions/runner-groups":
			if r.Header.Get("Authorization") != "token installation" {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			groups := page2
			if r.URL.Query().Get("page") == "1" {
				groups = nil
				for i := range 100 {
					groups = append(groups, map[string]any{"name": fmt.Sprint("other", i), "allows_public_repositories": false})
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": 100 + len(page2), "runner_groups": groups})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	g := &gitHub{
		jwt:            scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "app-jwt", nil }),
		apiURL:         srv.URL,
		org:            "example-org",
		installationID: 42,
		http:           srv.Client(),
	}
	tests := []struct {
		group string
		want  bool
		err   string
	}{
		{group: "bcvk", want: false},
		{group: "open", want: true},
		{group: "unset", want: true},
		{group: "absent", err: `no runner group "absent"`},
	}
	for _, tt := range tests {
		t.Run(tt.group, func(t *testing.T) {
			got, err := g.allowsPublic(t.Context(), tt.group)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got %v, want an error containing %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReadPrivateKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	// The PEM type is assembled so no key header appears in the source.
	keyType := strings.Join([]string{"RSA", "PRIVATE", "KEY"}, " ")
	dir := t.TempDir()
	tests := []struct {
		name string
		data []byte
		err  string
	}{
		{name: "pkcs1", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: x509.MarshalPKCS1PrivateKey(key)})},
		{name: "pkcs8", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: pkcs8})},
		{name: "not PEM", data: []byte("not-a-key-0123"), err: "no PEM block"},
		{name: "not a key", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: []byte("not-a-key-0123")}), err: "neither PKCS #1 nor PKCS #8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, tt.name)
			if err := os.WriteFile(path, tt.data, 0o600); err != nil {
				t.Fatal(err)
			}
			signer, err := readPrivateKey(path)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || strings.Contains(err.Error(), "not-a-key") {
					t.Fatalf("got %v, want an error containing %q and nothing of the file", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			jwt, err := (&scaleset.SignerJWTProvider{ClientID: "Iv1.0123", Signer: signer}).Token(t.Context())
			if err != nil || strings.Count(jwt, ".") != 2 {
				t.Errorf("signing a JWT: %q, %v", jwt, err)
			}
		})
	}
}

func TestAPIURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/org":          "https://api.github.com",
		"https://www.github.com/org":      "https://api.github.com",
		"https://example.ghe.com/org":     "https://api.example.ghe.com",
		"https://ghes.example.com/org":    "https://ghes.example.com/api/v3",
		"https://GitHub.com/org":          "https://api.github.com",
		"https://ghes.example.com:8443/o": "https://ghes.example.com:8443/api/v3",
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := apiURL(u); got != want {
			t.Errorf("apiURL(%s) = %s, want %s", in, got, want)
		}
	}
}
