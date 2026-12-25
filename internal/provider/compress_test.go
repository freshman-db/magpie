package provider

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestParseCompress(t *testing.T) {
	good := map[string]string{
		"zstd":      CompressZstd,
		" ZSTD ":    CompressZstd,
		"gzip":      CompressGzip,
		" Gzip\t":   CompressGzip,
		"":          "",
		"off":       "",
		" OFF ":     "",
		"default":   "",
		"none":      "",
		"no":        "",
		"false":     "",
		"  False  ": "",
	}
	for in, want := range good {
		got, ok := ParseCompress(in)
		if !ok || got != want {
			t.Errorf("ParseCompress(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	for _, bad := range []string{"br", "brotli", "deflate", "zlib", "identity", "zstd, gzip", "on", "yes", "true", "1", "lz4"} {
		if got, ok := ParseCompress(bad); ok || got != "" {
			t.Errorf("ParseCompress(%q) = (%q, %v), want (\"\", false)", bad, got, ok)
		}
	}
}

func TestCompressNormalizeTakesAndCopy(t *testing.T) {
	for in, want := range map[string]string{
		"zstd":    CompressZstd,
		" GZIP ":  CompressGzip,
		"off":     "",
		"default": "",
		"none":    "",
		"no":      "",
		"false":   "",
		"":        "",
		"brotli":  "",
	} {
		if got := normalize(Provider{ID: "x", Compress: in}).Compress; got != want {
			t.Errorf("normalize(Compress=%q) = %q, want %q", in, got, want)
		}
	}

	takesCases := []struct {
		name string
		p    Provider
		want bool
	}{
		{"keyless LAN provider", Provider{ID: "dp", Name: "dp", Responses: "http://10.0.0.5:8080/v1"}, true},
		{"keyed chat provider", Provider{ID: "relay", Key: "sk-1", Chat: "https://relay.example/v1"}, true},
		{"keyed anthropic provider", Provider{ID: "anth", Key: "sk-1", Anthropic: "https://anth.example"}, true},
		{"keyed gemini provider", Provider{ID: "gem", Key: "sk-1", Gemini: "https://gem.example/v1beta"}, true},
		{"decide provider", Provider{ID: "dec", Key: "sk-1", Decide: "https://dec.example"}, true},
		{"vertex provider", Provider{ID: "vertex", Preset: VertexPreset, Vertex: &Vertex{Project: "p"}}, true},
		{"bedrock access key", Provider{ID: "bedrock", Preset: "bedrock", AccessKeyID: "AK", SecretAccessKey: "SK", Chat: "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1"}, true},
		{"no endpoint", Provider{ID: "empty", Name: "Empty", Key: "sk-1"}, false},
		{"signed-in codex account", Provider{ID: "codex", Account: &Account{Agent: "codex"}, Responses: "https://chatgpt.com/backend-api/codex"}, false},
		{"signed-in claude account", Provider{ID: "claude", Account: &Account{Agent: "claude"}}, false},
		{"subscription id without account", Provider{ID: "codex", Responses: "https://relay.example/v1"}, false},
		{"gemini subscription id", Provider{ID: "gemini", Responses: "https://relay.example/v1"}, false},
		{"plugin provider", PluginForTest("grok", "grok"), false},
	}
	for _, tc := range takesCases {
		if got := tc.p.TakesCompress(); got != tc.want {
			t.Errorf("%s: TakesCompress() = %v, want %v", tc.name, got, tc.want)
		}
	}

	// WithSettingsOf / WithoutSettings treat Compress as a per-device setting.
	base := Provider{ID: "dp", Name: "dp", Responses: "http://10.0.0.5:8080/v1", Compress: CompressGzip}
	here := Provider{ID: "dp", Name: "dp", Responses: "http://10.0.0.9:8080/v1", Compress: CompressZstd}
	if got := WithSettingsOf(base, here); got.Compress != CompressZstd {
		t.Errorf("WithSettingsOf Compress = %q, want %q", got.Compress, CompressZstd)
	}
	if got := WithoutSettings(here); got.Compress != "" {
		t.Errorf("WithoutSettings Compress = %q, want empty", got.Compress)
	}

	// AddCopy inherits Compress when omitted and keeps explicit Compress.
	isolate(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	src := Provider{ID: "dp", Name: "dp", Responses: "http://127.0.0.1:8080/v1", Compress: CompressZstd}
	if err := Save(src); err != nil {
		t.Fatal(err)
	}
	id, err := AddCopy(Provider{Name: "dp copy", Responses: src.Responses}, "dp")
	if err != nil {
		t.Fatal(err)
	}
	if copied, err := Find(id); err != nil || copied.Compress != CompressZstd {
		t.Fatalf("AddCopy inherited Compress = %q, err = %v; want %q", copied.Compress, err, CompressZstd)
	}
	id2, err := AddCopy(Provider{Name: "dp gzip copy", Responses: src.Responses, Compress: CompressGzip}, "dp")
	if err != nil {
		t.Fatal(err)
	}
	if copied, err := Find(id2); err != nil || copied.Compress != CompressGzip {
		t.Fatalf("AddCopy explicit Compress = %q, err = %v; want %q", copied.Compress, err, CompressGzip)
	}
}

func TestProviderCompressed(t *testing.T) {
	// Opt-in provider compression must work even when the default Codex/OpenCode
	// compression test toggles are off.
	t.Cleanup(CodexZstdForTests(false))
	t.Cleanup(OpenCodeGzipForTests(false))

	body := []byte(`{"model":"m1","input":"` + string(bytes.Repeat([]byte("compress this repeated payload "), 200)) + `"}`)

	t.Run("zstd", func(t *testing.T) {
		for _, initialEnc := range []string{"", "identity", "IDENTITY"} {
			req, _ := http.NewRequest(http.MethodPost, "http://10.0.0.5:8080/v1/responses", bytes.NewReader(body))
			req.Header.Set("Content-Length", "999999")
			if initialEnc != "" {
				req.Header.Set("Content-Encoding", initialEnc)
			}
			n := ProviderCompressed(req, body, " ZSTD ")
			wire, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if req.Header.Get("Content-Encoding") != CompressZstd || req.Header.Get("Content-Length") != "" ||
				n != len(wire) || req.ContentLength != int64(n) || n >= len(body)/4 {
				t.Fatalf("enc=%q: sent %d of %d bytes, Content-Encoding=%q, header CL=%q, req CL=%d",
					initialEnc, n, len(body), req.Header.Get("Content-Encoding"), req.Header.Get("Content-Length"), req.ContentLength)
			}
			d, err := zstd.NewReader(nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := d.DecodeAll(wire, nil)
			d.Close()
			if err != nil || !bytes.Equal(out, body) || !json.Valid(out) {
				t.Fatalf("enc=%q: zstd decode len=%d err=%v", initialEnc, len(out), err)
			}
			again, err := req.GetBody()
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := io.ReadAll(again); !bytes.Equal(b, wire) {
				t.Errorf("enc=%q: GetBody returned %d different bytes", initialEnc, len(b))
			}
		}
	})

	t.Run("gzip", func(t *testing.T) {
		for _, initialEnc := range []string{"", "identity", "Identity"} {
			req, _ := http.NewRequest(http.MethodPost, "https://relay.example/v1/chat/completions", bytes.NewReader(body))
			req.Header.Set("Content-Length", "999999")
			if initialEnc != "" {
				req.Header.Set("Content-Encoding", initialEnc)
			}
			n := ProviderCompressed(req, body, "Gzip")
			wire, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if req.Header.Get("Content-Encoding") != CompressGzip || req.Header.Get("Content-Length") != "" ||
				n != len(wire) || req.ContentLength != int64(n) || n >= len(body)/4 {
				t.Fatalf("enc=%q: sent %d of %d bytes, Content-Encoding=%q, header CL=%q, req CL=%d",
					initialEnc, n, len(body), req.Header.Get("Content-Encoding"), req.Header.Get("Content-Length"), req.ContentLength)
			}
			zr, err := gzip.NewReader(bytes.NewReader(wire))
			if err != nil {
				t.Fatal(err)
			}
			out, err := io.ReadAll(zr)
			zr.Close()
			if err != nil || !bytes.Equal(out, body) || !json.Valid(out) {
				t.Fatalf("enc=%q: gzip decode len=%d err=%v", initialEnc, len(out), err)
			}
			again, err := req.GetBody()
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := io.ReadAll(again); !bytes.Equal(b, wire) {
				t.Errorf("enc=%q: GetBody returned %d different bytes", initialEnc, len(b))
			}
		}
	})

	t.Run("non-compact paths still compress", func(t *testing.T) {
		for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages", "/v1/compact-model", "/v1/compaction"} {
			for _, mode := range []string{CompressZstd, CompressGzip} {
				req, _ := http.NewRequest(http.MethodPost, "https://relay.example"+path, bytes.NewReader(body))
				n := ProviderCompressed(req, body, mode)
				if req.Header.Get("Content-Encoding") != mode || n >= len(body)/4 {
					t.Errorf("%s (%s): Content-Encoding=%q sent=%d of %d", path, mode, req.Header.Get("Content-Encoding"), n, len(body))
				}
			}
		}
	})

	t.Run("skips", func(t *testing.T) {
		if n := ProviderCompressed(nil, body, CompressZstd); n != len(body) {
			t.Errorf("nil req: returned %d, want %d", n, len(body))
		}
		// Non-POST
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			req, _ := http.NewRequest(method, "https://relay.example/v1/models", bytes.NewReader(body))
			if n := ProviderCompressed(req, body, CompressZstd); n != len(body) || req.Header.Get("Content-Encoding") != "" {
				t.Errorf("%s was compressed: n=%d enc=%q", method, n, req.Header.Get("Content-Encoding"))
			}
		}
		// Empty body
		req, _ := http.NewRequest(http.MethodPost, "https://relay.example/v1/responses", nil)
		if n := ProviderCompressed(req, nil, CompressZstd); n != 0 || req.Header.Get("Content-Encoding") != "" {
			t.Errorf("empty body was compressed: n=%d enc=%q", n, req.Header.Get("Content-Encoding"))
		}
		// Already encoded
		for _, enc := range []string{"gzip", "zstd", "br"} {
			req, _ := http.NewRequest(http.MethodPost, "https://relay.example/v1/responses", bytes.NewReader(body))
			req.Header.Set("Content-Encoding", enc)
			if n := ProviderCompressed(req, body, CompressZstd); n != len(body) || req.Header.Get("Content-Encoding") != enc {
				t.Errorf("already %q was re-encoded: n=%d enc=%q", enc, n, req.Header.Get("Content-Encoding"))
			}
		}
		// /compact paths stay plain for both zstd and gzip
		for _, path := range []string{"/compact", "/compact/", "/responses/compact", "/v1/responses/compact", "/responses/compact/"} {
			for _, mode := range []string{CompressZstd, CompressGzip} {
				req, _ := http.NewRequest(http.MethodPost, "https://relay.example"+path, bytes.NewReader(body))
				n := ProviderCompressed(req, body, mode)
				wire, _ := io.ReadAll(req.Body)
				if n != len(body) || req.ContentLength != int64(len(body)) || req.Header.Get("Content-Encoding") != "" || !bytes.Equal(wire, body) {
					t.Errorf("%s (%s) was compressed: n=%d CL=%d enc=%q", path, mode, n, req.ContentLength, req.Header.Get("Content-Encoding"))
				}
			}
		}
		// Off / empty / unknown modes stay plain
		for _, mode := range []string{"", CompressOff, "default", "none", "no", "false", "br", "unknown"} {
			req, _ := http.NewRequest(http.MethodPost, "https://relay.example/v1/responses", bytes.NewReader(body))
			n := ProviderCompressed(req, body, mode)
			wire, _ := io.ReadAll(req.Body)
			if n != len(body) || req.ContentLength != int64(len(body)) || req.Header.Get("Content-Encoding") != "" || !bytes.Equal(wire, body) {
				t.Errorf("mode %q compressed body: n=%d CL=%d enc=%q", mode, n, req.ContentLength, req.Header.Get("Content-Encoding"))
			}
		}
	})
}
