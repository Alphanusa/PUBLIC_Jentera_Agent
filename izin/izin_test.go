package izin

import (
	"bytes"
	"crypto/ed25519"
	"testing"
)

func TestVerify(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	_, other, _ := ed25519.GenerateKey(nil)
	request := []byte(`{"nonce":"a","argv":["id"]}`)
	good := Sign(key, request)

	if !Verify(pub, request, good) {
		t.Fatal("izin yang sah ditolak")
	}
	for name, ok := range map[string]bool{
		"permintaan diubah": Verify(pub, bytes.Replace(request, []byte("id"), []byte("sh"), 1), good),
		"kunci lain":        Verify(pub, request, Sign(other, request)),
		"tanpa konteks":     Verify(pub, request, string(ed25519.Sign(key, request))),
		"kosong":            Verify(pub, request, ""),
		"bukan base64":      Verify(pub, request, "!!"),
	} {
		if ok {
			t.Errorf("%s: izin diterima", name)
		}
	}
}

func TestParsePublicKey(t *testing.T) {
	for _, text := range []string{"", "AAAA", "bukan base64!"} {
		if _, err := ParsePublicKey(text); err == nil {
			t.Errorf("%q diterima", text)
		}
	}
}
