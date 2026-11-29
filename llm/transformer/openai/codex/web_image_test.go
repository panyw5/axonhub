package codex

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"golang.org/x/crypto/sha3"
)

func TestBuildLegacyRequirementsTokenShape(t *testing.T) {
	token, err := buildLegacyRequirementsToken(webImageUserAgent, []string{defaultPowScript}, "c/test/_")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "gAAAAAC") {
		t.Fatalf("unexpected prefix: %s", token[:16])
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(token, "gAAAAAC"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg []any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg) != 25 {
		t.Fatalf("expected 25-element config, got %d", len(cfg))
	}
	if cfg[4] != webImageUserAgent {
		t.Fatalf("ua mismatch: %v", cfg[4])
	}
	if cfg[6] != "c/test/_" {
		t.Fatalf("data_build mismatch: %v", cfg[6])
	}
}

func TestSolveProofTokenLenientDifficulty(t *testing.T) {
	// diff_len=1, target=0xFF: any digest first byte <= 0xFF → solved at i=0.
	token, err := solveProofToken("seed", "ff", webImageUserAgent, []string{defaultPowScript}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "gAAAAAB") {
		t.Fatalf("unexpected prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(token, "gAAAAAB"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg []any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg[3] != float64(0) || cfg[9] != float64(0) {
		t.Fatalf("expected i=0 slots, got %v %v", cfg[3], cfg[9])
	}
}

func TestSolveProofTokenMatchesHashContract(t *testing.T) {
	// Verify the emitted token is self-consistent: sha3_512(seed+b64) satisfies difficulty.
	seed := "0.12345"
	token, err := solveProofToken(seed, "00ff", webImageUserAgent, []string{defaultPowScript}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	h := sha3.New512()
	h.Write([]byte(seed))
	h.Write([]byte(strings.TrimPrefix(token, "gAAAAAB")))
	digest := h.Sum(nil)
	target, _ := hex.DecodeString("00ff")
	if compareBytes(digest[:2], target) > 0 {
		t.Fatalf("digest does not satisfy difficulty: %x", digest[:2])
	}
}

func TestWebpDimensions(t *testing.T) {
	// Minimal VP8X: RIFF....WEBPVP8X....\n flags + 3-byte w-1 + 3-byte h-1
	vp8x := append([]byte("RIFF"), 0, 0, 0, 0)
	vp8x = append(vp8x, []byte("WEBPVP8X")...)
	vp8x = append(vp8x, 10, 0, 0, 0)
	vp8x = append(vp8x, 0, 0, 0, 0) // flags/reserved
	vp8x = append(vp8x, 255, 0, 0)  // w-1 = 255 → 256
	vp8x = append(vp8x, 127, 0, 0)  // h-1 = 127 → 128
	w, h, ok := webpDimensions(vp8x)
	if !ok || w != 256 || h != 128 {
		t.Fatalf("got %dx%d ok=%v", w, h, ok)
	}
}

func TestScanSSEPayloads(t *testing.T) {
	body := []byte(`data: {"v":{"message":{"id":"m1"}},"conversation_id":"conv-1"}

data: {"message":{"author":{"role":"tool"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file_00000000abcdabcdabcdabcdabcd"}]}}}

data: {"message":{"author":{"role":"user"},"content":{"parts":[{"asset_pointer":"file-service://file-uploaded1"}]}}}

data: [DONE]
`)
	conv, fids, sids := scanSSEPayloads(body, map[string]bool{"file-uploaded1": true})
	if conv != "conv-1" {
		t.Fatalf("conversation id: %s", conv)
	}
	if len(fids) != 1 || fids[0] != "file_00000000abcdabcdabcdabcdabcd" {
		t.Fatalf("file ids: %v", fids)
	}
	if len(sids) != 0 {
		t.Fatalf("sediment ids: %v", sids)
	}
}
