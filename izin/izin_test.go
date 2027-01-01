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
	good, terminal := Sign(key, request, false), Sign(key, request, true)

	if !Verify(pub, request, false, good) || !Verify(pub, request, true, terminal) {
		t.Fatal("izin yang sah ditolak")
	}
	for name, ok := range map[string]bool{
		"permintaan diubah": Verify(pub, bytes.Replace(request, []byte("id"), []byte("sh"), 1), false, good),
		"kunci lain":        Verify(pub, request, false, Sign(other, request, false)),
		"tanpa konteks":     Verify(pub, request, false, string(ed25519.Sign(key, request))),
		"kosong":            Verify(pub, request, false, ""),
		"bukan base64":      Verify(pub, request, false, "!!"),
		// Jentera lama menandatangani semua permintaan tanpa memperingatkan terminalnya.
		"terminal tanpa peringatan": Verify(pub, request, true, good),
		"tanpa terminal":            Verify(pub, request, false, terminal),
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
