package gui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// A provider's Compress setting, set with `magpie provider set <id> compress=`,
// is not in the editor: saving the provider from the GUI must preserve it
// across custom keyed, keyless LAN, and preset providers.
func TestProviderSaveKeepsCompress(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	cases := []struct {
		name string
		seed provider.Provider
		body string
	}{
		{
			name: "custom keyed",
			seed: provider.Provider{ID: "or", Name: "OpenRouter", Chat: "https://example.invalid/v1", Key: "k"},
			body: `{"id":"or","name":"OpenRouter","chat":"https://example.invalid/v1"}`,
		},
		{
			name: "keyless LAN",
			seed: provider.Provider{ID: "dp", Name: "dp", Responses: "http://127.0.0.1:8080/v1"},
			body: `{"id":"dp","name":"dp","responses":"http://127.0.0.1:8080/v1"}`,
		},
		{
			name: "preset without URLs",
			seed: func() provider.Provider {
				p, err := provider.FromPreset("deepseek")
				if err != nil {
					t.Fatal(err)
				}
				p.Key = "sk-test"
				return p
			}(),
			body: `{"id":"deepseek","preset":"deepseek","name":"DeepSeek"}`,
		},
	}

	for _, tc := range cases {
		for _, set := range []string{provider.CompressZstd, provider.CompressGzip} {
			t.Run(tc.name+"/"+set, func(t *testing.T) {
				p := tc.seed
				p.Compress = set
				if err := provider.Save(p); err != nil {
					t.Fatal(err)
				}
				mux := http.NewServeMux()
				providerRoutes(mux, nil)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/provider/save", strings.NewReader(tc.body)))
				if w.Code != 200 {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				got, err := provider.Find(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Compress != set {
					t.Fatalf("compress %q after editor save, want %q kept", got.Compress, set)
				}
			})
		}
	}
}
