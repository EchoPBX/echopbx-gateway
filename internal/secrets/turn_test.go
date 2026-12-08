package secrets

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"testing"
	"time"
)

func TestTURNRESTCredentialMatchesCoturnSharedSecretScheme(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	username, credential, err := TURNRESTCredential(secret, "echopbx-agent-1", expires)
	if err != nil {
		t.Fatal(err)
	}
	wantUsername := fmt.Sprintf("%d:echopbx-agent-1", expires.Unix())
	if username != wantUsername {
		t.Fatalf("username=%q want %q", username, wantUsername)
	}
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write([]byte(wantUsername))
	if want := base64.StdEncoding.EncodeToString(mac.Sum(nil)); credential != want {
		t.Fatalf("credential=%q want %q", credential, want)
	}
}

func TestTURNRESTCredentialRejectsWeakSecretAndMalformedSubject(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	if _, _, err := TURNRESTCredential([]byte("short"), "agent", expires); err == nil {
		t.Fatal("short shared secret must be rejected")
	}
	secret := []byte("0123456789abcdef0123456789abcdef")
	for _, subject := range []string{"", "agent:other", "agent\nother"} {
		if _, _, err := TURNRESTCredential(secret, subject, expires); err == nil {
			t.Fatalf("subject %q should be rejected", subject)
		}
	}
}
