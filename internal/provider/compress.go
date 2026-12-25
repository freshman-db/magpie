package provider

import (
	"net/http"
	"strings"
)

// The ways a custom or key-based provider's HTTP POST request bodies can be
// compressed: CompressZstd sends zstd, CompressGzip sends gzip, and ""
// (default / CompressOff) sends them plain.
const (
	CompressZstd = "zstd"
	CompressGzip = "gzip"
	CompressOff  = "off"
)

// ParseCompress is the Compress setting v selects: zstd, gzip, or "" for
// off/default (off, default, none, no, false, or empty); ok is false for
// anything else.
func ParseCompress(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case CompressZstd:
		return CompressZstd, true
	case CompressGzip:
		return CompressGzip, true
	case "", CompressOff, "default", "none", "no", "false":
		return "", true
	}
	return "", false
}

// TakesCompress says Compress can be set for p: a custom or key-based
// provider with an endpoint (keyless LAN providers included). Signed-in
// accounts, subscriptions, and plugins do not take compress=zstd|gzip.
func (p Provider) TakesCompress() bool {
	return p.Account == nil && hasEndpoint(p) && !subscriptionID(p.ID)
}

// ProviderCompressed sends req's body, body, compressed with zstd or gzip
// according to mode when req is a non-empty HTTP POST not targeting /compact
// and not already encoded. It is called once the body is final and signed,
// and returns the bytes that go on the wire. The body is still plain
// everywhere magpie keeps or shows it; GetBody returns the compressed bytes
// for retries. A provider whose signature covers the body signs again
// after compression (Bedrock's AWS access key).
func ProviderCompressed(req *http.Request, body []byte, mode string) int {
	if req == nil || req.Method != http.MethodPost || len(body) == 0 {
		return len(body)
	}
	if req.URL != nil && strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/compact") {
		return len(body)
	}
	if alreadyEncoded(req) {
		return len(body)
	}
	kind, ok := ParseCompress(mode)
	if !ok || kind == "" {
		return len(body)
	}
	var z []byte
	switch kind {
	case CompressZstd:
		z = codexZstd.EncodeAll(body, make([]byte, 0, len(body)/8+64))
	case CompressGzip:
		var err error
		if z, err = openCodeGzip(body); err != nil {
			return len(body)
		}
	}
	return setEncodedBody(req, z, kind)
}

// alreadyEncoded says req already carries a Content-Encoding other than
// identity.
func alreadyEncoded(req *http.Request) bool {
	enc := req.Header.Get("Content-Encoding")
	return enc != "" && !strings.EqualFold(enc, "identity")
}

// setEncodedBody puts z on req as its body with Content-Encoding enc, and
// returns z's length: the wire bytes, and what GetBody sends again.
func setEncodedBody(req *http.Request, z []byte, enc string) int {
	SetBody(req, z)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Del("Content-Length")
	req.Header.Set("Content-Encoding", enc)
	return len(z)
}
