package secrets

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TURNRESTCredential creates a time-limited coturn TURN REST API credential.
// Coturn's shared-secret mechanism specifically uses HMAC-SHA1 and standard
// base64 for the credential value.
func TURNRESTCredential(sharedSecret []byte, subject string, expiresAt time.Time) (username, credential string, err error) {
	if len(sharedSecret) < 32 {
		return "", "", errors.New("TURN shared secret must be at least 32 bytes")
	}
	subject = strings.TrimSpace(subject)
	if subject == "" || strings.ContainsAny(subject, ":\r\n") || len(subject) > 160 {
		return "", "", errors.New("invalid TURN credential subject")
	}
	expiry := expiresAt.UTC().Unix()
	if expiry <= 0 {
		return "", "", errors.New("TURN credential expiry must be after the Unix epoch")
	}
	username = fmt.Sprintf("%d:%s", expiry, subject)
	mac := hmac.New(sha1.New, sharedSecret)
	_, _ = mac.Write([]byte(username))
	credential = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return username, credential, nil
}
