package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

func TestProviderSetCompress(t *testing.T) {
	// applyPairs on a keyless custom LAN provider (like dp).
	dp := provider.Provider{ID: "dp", Name: "dp", Responses: "http://10.0.0.5:8080/v1"}
	for _, c := range []struct{ v, want string }{
		{"zstd", provider.CompressZstd},
		{"gzip", provider.CompressGzip},
		{"ZSTD", provider.CompressZstd},
		{" Gzip ", provider.CompressGzip},
		{"off", ""},
		{"default", ""},
		{"none", ""},
		{"no", ""},
		{"false", ""},
	} {
		if err := applyPairs(&dp, []string{"compress=" + c.v}); err != nil || dp.Compress != c.want {
			t.Fatalf("compress=%s: err=%v got=%q want=%q", c.v, err, dp.Compress, c.want)
		}
	}

	// Invalid value must fail without mutating p.Compress.
	dp.Compress = provider.CompressZstd
	if err := applyPairs(&dp, []string{"compress=br"}); err == nil || !strings.Contains(err.Error(), "compress=zstd|gzip|off") || dp.Compress != provider.CompressZstd {
		t.Fatalf("compress=br: err=%v got=%q", err, dp.Compress)
	}

	// Order independence during provider add (compress= before responses=).
	adding := provider.Provider{Name: "lan-dp"}
	if err := applyPairs(&adding, []string{"compress=zstd", "responses=http://10.0.0.5:8080/v1"}); err != nil || adding.Compress != provider.CompressZstd {
		t.Fatalf("compress before endpoint: err=%v got=%q", err, adding.Compress)
	}

	// Signed-in accounts, subscription IDs, and endpoint-less providers reject
	// zstd/gzip without mutating Compress, while allowing off/default.
	for _, p := range []provider.Provider{
		{ID: "codex", Name: "ChatGPT", Account: &provider.Account{Agent: "codex"}, Responses: "https://chatgpt.com/backend-api/codex"},
		{ID: "claude", Name: "Claude", Account: &provider.Account{Agent: "claude"}},
		{ID: "gemini", Name: "Gemini", Responses: "https://x/v1"},
		{ID: "empty", Name: "Empty"},
	} {
		for _, mode := range []string{"zstd", "gzip"} {
			got := p
			if err := applyPairs(&got, []string{"compress=" + mode}); err == nil || got.Compress != "" {
				t.Errorf("%s took compress=%s: err=%v got=%q", p.ID, mode, err, got.Compress)
			}
		}
		for _, off := range []string{"off", "default"} {
			got := p
			if err := applyPairs(&got, []string{"compress=" + off}); err != nil || got.Compress != "" {
				t.Errorf("%s refused compress=%s: err=%v got=%q", p.ID, off, err, got.Compress)
			}
		}
	}

	if !strings.Contains(providerUsage, "compress=zstd|gzip|off") {
		t.Error("providerUsage does not document compress=zstd|gzip|off")
	}
}

func TestProviderSetAndShowCompressCLI(t *testing.T) {
	groupsHome(t)
	// Add a signed-in Codex account and a keyless custom LAN provider (dp).
	dir := filepath.Join(os.Getenv("HOME"), ".codex")
	t.Setenv("CODEX_HOME", dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"compress-test","account_id":"acct-compress"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := provider.Save(provider.Provider{ID: "dp", Name: "dp", Responses: "http://127.0.0.1:8080/v1"}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ set, want string }{
		{"zstd", provider.CompressZstd},
		{"GZIP", provider.CompressGzip},
		{"off", ""},
		{"ZSTD", provider.CompressZstd},
		{"default", ""},
	} {
		out, err := runOut(t, "provider", "set", "dp", "compress="+c.set)
		if err != nil {
			t.Fatalf("provider set dp compress=%s: %v (%s)", c.set, err, out)
		}
		p, err := provider.Find("dp")
		if err != nil || p.Compress != c.want {
			t.Fatalf("compress=%s: reload Compress=%q err=%v, want %q", c.set, p.Compress, err, c.want)
		}
		raw, err := os.ReadFile(provider.Path())
		if err != nil {
			t.Fatal(err)
		}
		hasField := strings.Contains(string(raw), `"compress": "`+c.want+`"`)
		if c.want != "" && !hasField {
			t.Errorf("compress=%s not persisted in providers.json: %s", c.set, raw)
		}
		if c.want == "" && strings.Contains(string(raw), `"compress"`) {
			t.Errorf("compress=%s should be omitted from providers.json: %s", c.set, raw)
		}
		shown, err := runOut(t, "provider", "show", "dp")
		if err != nil {
			t.Fatalf("provider show dp: %v", err)
		}
		if c.want != "" && (!strings.Contains(shown, "compress") || !strings.Contains(shown, c.want)) {
			t.Errorf("provider show dp after compress=%s missing compress line:\n%s", c.set, shown)
		}
		if c.want == "" && strings.Contains(shown, "compress") {
			t.Errorf("provider show dp after compress=%s should omit compress:\n%s", c.set, shown)
		}
	}

	// Invalid value and signed-in account zstd/gzip must not modify providers.json.
	before, err := os.ReadFile(provider.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"provider", "set", "dp", "compress=br"},
		{"provider", "set", "codex", "compress=zstd"},
		{"provider", "set", "codex", "compress=gzip"},
	} {
		out, err := runOut(t, args...)
		if err == nil || strings.Contains(out, "saved") {
			t.Errorf("%v unexpectedly succeeded: err=%v out=%s", args, err, out)
		}
	}
	after, err := os.ReadFile(provider.Path())
	if err != nil || string(before) != string(after) {
		t.Fatalf("rejected compress= commands modified providers.json: err=%v", err)
	}

	// compress=off is allowed on a signed-in account.
	if out, err := runOut(t, "provider", "set", "codex", "compress=off"); err != nil {
		t.Fatalf("provider set codex compress=off failed: %v (%s)", err, out)
	}

	// provider add supports compress= on a keyless LAN provider.
	if out, err := runOut(t, "provider", "add", "dp2", "responses=http://127.0.0.1:8081/v1", "compress=zstd"); err != nil {
		t.Fatalf("provider add dp2 compress=zstd: %v (%s)", err, out)
	}
	if p, err := provider.Find("dp2"); err != nil || p.Compress != provider.CompressZstd {
		t.Fatalf("added dp2 Compress=%q err=%v, want zstd", p.Compress, err)
	}
}
