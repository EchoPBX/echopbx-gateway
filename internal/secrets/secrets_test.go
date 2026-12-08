package secrets

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestGenerateSIPPassword(t *testing.T) {
	first, err := GenerateSIPPassword()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GenerateSIPPassword()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 64 || first == second {
		t.Fatalf("generated SIP passwords should be distinct 256-bit hex strings")
	}
	if _, err := hex.DecodeString(first); err != nil {
		t.Fatalf("password is not hex-encoded: %v", err)
	}
}

func TestSealAndOpen(t *testing.T) {
	box, err := New(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("twilio-secret")
	ciphertext, err := box.Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, plain) {
		t.Fatal("ciphertext contains plaintext")
	}
	opened, err := box.Open(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(opened, plain) {
		t.Fatalf("opened secret=%q, want %q", opened, plain)
	}
	if _, err := box.Open(ciphertext[:4]); err == nil {
		t.Fatal("truncated ciphertext should fail")
	}
}
