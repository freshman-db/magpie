package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/sigv4"
	"github.com/yetone/magpie/internal/testenv"
)

type capturedUpstream struct {
	path   string
	enc    string
	wire   []byte
	length int64
}

func decodeCompressed(t *testing.T, enc string, wire []byte) []byte {
	t.Helper()
	switch enc {
	case "":
		return wire
	case "zstd":
		d, err := zstd.NewReader(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		out, err := d.DecodeAll(wire, nil)
		if err != nil {
			t.Fatalf("zstd decode: %v", err)
		}
		return out
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(wire))
		if err != nil {
			t.Fatalf("gzip reader: %v", err)
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("gzip decode: %v", err)
		}
		return out
	default:
		t.Fatalf("unexpected Content-Encoding %q", enc)
		return nil
	}
}

func TestProviderCompressZstdAndGzip(t *testing.T) {
	const sseReply = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"model\":\"m1\"}}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"pong\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"usage\":{\"input_tokens\":7,\"output_tokens\":1}}}\n\n"

	longInput := strings.Repeat("The quick brown fox jumps over the lazy dog in a repeatable custom provider prompt. ", 80)

	cases := []struct {
		name     string
		id       string
		key      string
		compress string
		wantEnc  string
	}{
		{"keyed zstd", "fake", "k", provider.CompressZstd, "zstd"},
		{"keyless LAN zstd", "dp", "", provider.CompressZstd, "zstd"},
		{"keyed gzip", "fake", "k", provider.CompressGzip, "gzip"},
		{"keyless LAN gzip", "dp", "", provider.CompressGzip, "gzip"},
		{"explicit off stays plain", "fake", "k", provider.CompressOff, ""},
		{"empty stays plain", "fake", "k", "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			noRests()
			t.Cleanup(noRests)
			t.Setenv("XDG_CONFIG_HOME", testenv.TempDir(t))
			t.Setenv("XDG_CACHE_HOME", testenv.TempDir(t))

			var mu sync.Mutex
			var got []capturedUpstream
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wire, _ := io.ReadAll(r.Body)
				mu.Lock()
				got = append(got, capturedUpstream{
					path:   r.URL.Path,
					enc:    r.Header.Get("Content-Encoding"),
					wire:   wire,
					length: r.ContentLength,
				})
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, sseReply)
			}))
			t.Cleanup(up.Close)

			p := provider.Provider{
				ID:        tc.id,
				Name:      tc.id,
				Key:       tc.key,
				Responses: up.URL + "/v1",
				Models:    []string{"m1"},
				Compress:  tc.compress,
			}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}

			payload, _ := json.Marshal(map[string]any{
				"model":  tc.id + "/m1",
				"stream": true,
				"input":  longInput,
			})
			srv := New()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pong") {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}

			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("upstream called %d times, want 1", len(got))
			}
			c := got[0]
			if c.path != "/v1/responses" || c.enc != tc.wantEnc {
				t.Fatalf("path=%q enc=%q, want /v1/responses %q", c.path, c.enc, tc.wantEnc)
			}
			if c.length != int64(len(c.wire)) {
				t.Fatalf("Content-Length=%d, wire=%d", c.length, len(c.wire))
			}
			plain := decodeCompressed(t, c.enc, c.wire)
			var parsed struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(plain, &parsed); err != nil || parsed.Model != "m1" {
				t.Fatalf("decoded JSON invalid: err=%v model=%q", err, parsed.Model)
			}
			if tc.wantEnc != "" && len(c.wire) >= len(plain)/4 {
				t.Fatalf("expected compressed wire bytes: wire=%d plain=%d", len(c.wire), len(plain))
			}
			if tr := srv.Traffic(); tr.Up != int64(len(c.wire)) {
				t.Fatalf("Traffic().Up = %d, want wire bytes %d (plain=%d)", tr.Up, len(c.wire), len(plain))
			}
		})
	}
}

func TestProviderCompressCompactStaysPlain(t *testing.T) {
	const compactReply = `{"id":"resp_c1","object":"response.compaction","created_at":1,"output":[{"type":"compaction","id":"cmp_1","encrypted_content":"gAAAAopaque=="}],"usage":{"input_tokens":120,"output_tokens":30,"total_tokens":150}}`

	for _, mode := range []string{provider.CompressZstd, provider.CompressGzip} {
		t.Run(mode, func(t *testing.T) {
			noRests()
			t.Cleanup(noRests)
			t.Setenv("XDG_CONFIG_HOME", testenv.TempDir(t))
			t.Setenv("XDG_CACHE_HOME", testenv.TempDir(t))

			var mu sync.Mutex
			var got []capturedUpstream
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wire, _ := io.ReadAll(r.Body)
				mu.Lock()
				got = append(got, capturedUpstream{
					path:   r.URL.Path,
					enc:    r.Header.Get("Content-Encoding"),
					wire:   wire,
					length: r.ContentLength,
				})
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, compactReply)
			}))
			t.Cleanup(up.Close)

			if err := provider.Save(provider.Provider{
				ID:        "fake",
				Name:      "Fake",
				Key:       "k",
				Responses: up.URL + "/v1",
				Models:    []string{"m1"},
				Compress:  mode,
			}); err != nil {
				t.Fatal(err)
			}

			body := `{"model":"fake/m1","instructions":"summarise","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("compact me ", 80) + `"}]}]}`
			code, out := post(t, "/v1/responses/compact", body)
			if code != 200 || !strings.Contains(out, "response.compaction") {
				t.Fatalf("status %d: %s", code, out)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || got[0].path != "/v1/responses/compact" || got[0].enc != "" || !json.Valid(got[0].wire) {
				t.Fatalf("compact request went %+v, want plain valid JSON at /v1/responses/compact", got)
			}
		})
	}
}

func TestProviderCompressPrecedence(t *testing.T) {
	t.Run("opencode", func(t *testing.T) {
		for _, openCodeOn := range []bool{true, false} {
			name := "gzip-off"
			if openCodeOn {
				name = "gzip-on"
			}
			t.Run(name, func(t *testing.T) {
				t.Cleanup(provider.OpenCodeGzipForTests(openCodeOn))
				noRests()
				t.Cleanup(noRests)
				t.Setenv("XDG_CONFIG_HOME", testenv.TempDir(t))
				t.Setenv("XDG_CACHE_HOME", testenv.TempDir(t))

				if err := provider.Save(provider.Provider{
					ID:       "zen",
					Name:     "Zen",
					Key:      "public",
					Chat:     "https://opencode.ai/zen/v1",
					Models:   []string{"kimi-k2.6"},
					Compress: provider.CompressZstd,
				}); err != nil {
					t.Fatal(err)
				}

				var got capturedUpstream
				s := New()
				s.client = &http.Client{Transport: countTransport(func(r *http.Request) (*http.Response, error) {
					wire, _ := io.ReadAll(r.Body)
					r.Body.Close()
					got = capturedUpstream{path: r.URL.Path, enc: r.Header.Get("Content-Encoding"), wire: wire, length: r.ContentLength}
					return &http.Response{
						StatusCode: 200,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"id":"c","object":"chat.completion","model":"kimi-k2.6","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}]}`)),
					}, nil
				})}

				payload := `{"model":"zen/kimi-k2.6","messages":[{"role":"user","content":"` + strings.Repeat("hello ", 120) + `"}]}`
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload)))
				if rec.Code != 200 {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				wantEnc := ""
				if openCodeOn {
					wantEnc = "gzip"
				}
				if got.enc != wantEnc {
					t.Fatalf("OpenCode URL with Compress=zstd sent %q, want %q", got.enc, wantEnc)
				}
				plain := decodeCompressed(t, got.enc, got.wire)
				if !json.Valid(plain) {
					t.Fatalf("decoded body is not valid JSON: %.80q", plain)
				}
			})
		}
	})

	t.Run("codex", func(t *testing.T) {
		for _, codexOn := range []bool{true, false} {
			name := "zstd-off"
			if codexOn {
				name = "zstd-on"
			}
			t.Run(name, func(t *testing.T) {
				t.Cleanup(provider.CodexZstdForTests(codexOn))
				var mu sync.Mutex
				var got capturedUpstream
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					wire, _ := io.ReadAll(r.Body)
					mu.Lock()
					got = capturedUpstream{path: r.URL.Path, enc: r.Header.Get("Content-Encoding"), wire: wire, length: r.ContentLength}
					mu.Unlock()
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, sse(`data: {"type":"response.completed","response":{"id":"r1"}}`))
				}))
				t.Cleanup(up.Close)

				was := provider.CodexBase
				provider.CodexBase = up.URL + "/backend-api/codex"
				t.Cleanup(func() { provider.CodexBase = was })

				p := provider.Provider{
					ID:        "codex",
					Name:      "ChatGPT",
					Account:   &provider.Account{Agent: "codex", User: "u@example.com"},
					Responses: provider.CodexBase,
					Compress:  provider.CompressGzip,
				}
				s := New()
				body := []byte(`{"model":"gpt-5.5","stream":true,"input":"` + strings.Repeat("codex turn ", 100) + `"}`)
				res, err := s.forwardOnce(context.Background(), p, provider.Responses, "/responses", body, http.Header{})
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()

				mu.Lock()
				defer mu.Unlock()
				wantEnc := ""
				if codexOn {
					wantEnc = "zstd"
				}
				if got.enc != wantEnc {
					t.Fatalf("Codex account with Compress=gzip sent %q, want %q", got.enc, wantEnc)
				}
				plain := decodeCompressed(t, got.enc, got.wire)
				if !json.Valid(plain) {
					t.Fatalf("decoded body is not valid JSON: %.80q", plain)
				}
			})
		}
	})

	t.Run("non-codex signed-in account stays plain", func(t *testing.T) {
		var mu sync.Mutex
		var got capturedUpstream
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wire, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = capturedUpstream{path: r.URL.Path, enc: r.Header.Get("Content-Encoding"), wire: wire, length: r.ContentLength}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(up.Close)

		p := provider.Provider{
			ID:       "custom-acct",
			Name:     "Signed-in",
			Account:  &provider.Account{Agent: "other", User: "u@example.com"},
			Chat:     up.URL + "/v1",
			Compress: provider.CompressZstd,
		}
		s := New()
		body := []byte(`{"model":"m1","messages":[{"role":"user","content":"` + strings.Repeat("plain ", 100) + `"}]}`)
		res, err := s.forwardOnce(context.Background(), p, provider.Chat, "/chat/completions", body, http.Header{})
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()

		mu.Lock()
		defer mu.Unlock()
		if got.enc != "" || !json.Valid(got.wire) {
			t.Fatalf("signed-in account with Compress=zstd sent %q, want plain JSON", got.enc)
		}
	})

	t.Run("remote_dict", func(t *testing.T) {
		freshDicts(t)
		var mu sync.Mutex
		var got []struct {
			enc, keep string
		}
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wire, _ := io.ReadAll(r.Body)
			enc := r.Header.Get("Content-Encoding")
			keep := r.Header.Get(KeepBodyHeader)
			mu.Lock()
			got = append(got, struct {
				enc, keep string
			}{enc: enc, keep: keep})
			mu.Unlock()

			// Decode incoming remote-dict body and advertise KeptBodyHeader so turn 2 uses dcz.
			plain := wire
			if enc == "dcz" {
				sum := mustSum(t, r.Header.Get(availableDictHeader))
				dict := heldDicts.get("peer", sum)
				rd, err := dczReader(bytes.NewReader(wire), dict)
				if err != nil {
					t.Errorf("dczReader: %v", err)
				} else {
					plain, _ = io.ReadAll(rd)
				}
			}
			sum := heldDicts.put("peer", plain)
			w.Header().Set(KeptBodyHeader, sfBinary(sum))
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(up.Close)

		p := provider.Provider{
			ID:       "office",
			Name:     "Office",
			Preset:   provider.RemoteMagpiePreset,
			Key:      "rk",
			Chat:     up.URL + "/v1",
			Compress: provider.CompressGzip,
		}
		s := New()
		chat := newAgentChat(t, 1)
		for i := range 2 {
			body := chat.turn(i)
			res, err := s.forwardOnce(context.Background(), p, provider.Chat, "/chat/completions", body, http.Header{})
			if err != nil {
				t.Fatalf("turn %d: %v", i, err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("got %d upstream requests, want 2", len(got))
		}
		// Turn 1: sendDict offered dcz and sent plain; ProviderCompressed must NOT gzip it.
		if got[0].keep != "dcz" || got[0].enc != "" {
			t.Fatalf("turn 1: keep=%q enc=%q, want keep=dcz enc=\"\"", got[0].keep, got[0].enc)
		}
		// Turn 2: sendDict sent dcz; ProviderCompressed must NOT gzip or double-compress it.
		if got[1].enc != "dcz" {
			t.Fatalf("turn 2: enc=%q, want dcz", got[1].enc)
		}
	})
}

func TestProviderCompressBedrockAccessKeyResigns(t *testing.T) {
	noRests()
	t.Cleanup(noRests)
	t.Setenv("XDG_CONFIG_HOME", testenv.TempDir(t))
	t.Setenv("XDG_CACHE_HOME", testenv.TempDir(t))

	const (
		accessID = "AKIDEXAMPLE"
		secret   = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
	)
	type signedTurn struct {
		enc  string
		wire []byte
		auth string
		at   time.Time
		head http.Header
		url  *url.URL
		host string
	}
	var mu sync.Mutex
	var got signedTurn
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, _ := io.ReadAll(r.Body)
		at, _ := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		mu.Lock()
		got = signedTurn{
			enc:  r.Header.Get("Content-Encoding"),
			wire: wire,
			auth: r.Header.Get("Authorization"),
			at:   at,
			head: r.Header.Clone(),
			url:  r.URL,
			host: r.Host,
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(up.Close)

	p := provider.Provider{
		ID:              "bedrock",
		Name:            "Bedrock",
		Preset:          "bedrock",
		AccessKeyID:     accessID,
		SecretAccessKey: secret,
		Chat:            up.URL + "/openai/v1",
		Models:          []string{"m1"},
		Compress:        provider.CompressZstd,
	}
	s := New()
	body := []byte(`{"model":"m1","messages":[{"role":"user","content":"` + strings.Repeat("signed bedrock ", 80) + `"}]}`)
	res, err := s.forwardOnce(context.Background(), p, provider.Chat, "/chat/completions", body, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if got.enc != provider.CompressZstd || len(got.wire) >= len(body) {
		t.Fatalf("sent %q of %d bytes, want zstd smaller than %d", got.enc, len(got.wire), len(body))
	}
	u := *got.url
	u.Scheme, u.Host = "http", got.host
	check := &http.Request{Method: http.MethodPost, URL: &u, Host: got.host, Header: got.head.Clone()}
	check.Header.Del("Authorization")
	sigv4.Signer{ID: accessID, Secret: secret, Region: "us-east-1", Service: "bedrock", Few: true, Twice: true}.
		Sign(check, sigv4.Hash(got.wire), got.at)
	if want := check.Header.Get("Authorization"); got.auth != want {
		t.Fatalf("Authorization was not signed over the compressed body:\n got %s\nwant %s", got.auth, want)
	}
}

func TestProviderCompressRetryGetBody(t *testing.T) {
	for _, mode := range []string{provider.CompressZstd, provider.CompressGzip} {
		t.Run(mode, func(t *testing.T) {
			noRests()
			t.Cleanup(noRests)
			t.Setenv("XDG_CONFIG_HOME", testenv.TempDir(t))
			t.Setenv("XDG_CACHE_HOME", testenv.TempDir(t))

			var mu sync.Mutex
			var tries []capturedUpstream
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wire, _ := io.ReadAll(r.Body)
				mu.Lock()
				tries = append(tries, capturedUpstream{
					path:   r.URL.Path,
					enc:    r.Header.Get("Content-Encoding"),
					wire:   wire,
					length: r.ContentLength,
				})
				mu.Unlock()
				if r.Header.Get("x-api-key") != "" && r.Header.Get("Authorization") != "" {
					w.WriteHeader(http.StatusUnauthorized)
					io.WriteString(w, `{"error":{"type":"authentication_error","message":"鉴权 header， x-api-key 和 Authorization 不可以同时存在"}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`)
			}))
			t.Cleanup(up.Close)

			if err := provider.Save(provider.Provider{
				ID:        "relay",
				Name:      "Relay",
				Key:       "sk-retry",
				Anthropic: up.URL,
				Models:    []string{"claude-sonnet-4-5"},
				Compress:  mode,
			}); err != nil {
				t.Fatal(err)
			}

			srv := New()
			payload := `{"model":"relay/claude-sonnet-4-5","max_tokens":100,"messages":[{"role":"user","content":"` + strings.Repeat("retry me compressed ", 100) + `"}]}`
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(payload)))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pong") {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}

			mu.Lock()
			defer mu.Unlock()
			if len(tries) != 2 {
				t.Fatalf("upstream saw %d tries, want 2", len(tries))
			}
			firstPlain := decodeCompressed(t, tries[0].enc, tries[0].wire)
			for i, tr := range tries {
				if tr.enc != mode || tr.length != int64(len(tr.wire)) {
					t.Fatalf("try %d: enc=%q CL=%d wire=%d, want %q", i, tr.enc, tr.length, len(tr.wire), mode)
				}
				plain := decodeCompressed(t, tr.enc, tr.wire)
				if !json.Valid(plain) || !bytes.Equal(plain, firstPlain) {
					t.Fatalf("try %d decoded body mismatch", i)
				}
			}
			if !bytes.Equal(tries[0].wire, tries[1].wire) {
				t.Error("the retry sent different compressed bytes")
			}
			wantUp := int64(len(tries[0].wire) + len(tries[1].wire))
			if gotUp := srv.Traffic().Up; gotUp != wantUp {
				t.Fatalf("Traffic().Up = %d, want sum of both compressed tries %d", gotUp, wantUp)
			}
		})
	}
}
