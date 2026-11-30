// Package billing verifies and records Stripe test-mode events.
package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	MaxSignatureBytes  = 4096
	signatureTolerance = 5 * time.Minute
)

var errSignature = errors.New("invalid webhook signature")

// VerifySignature checks Stripe's timestamp and every v1 MAC against every active secret.
// Format: https://docs.stripe.com/webhooks#verify-webhook-signatures-manually
func VerifySignature(payload []byte, header string, secrets []string, now time.Time) error {
	if len(header) == 0 || len(header) > MaxSignatureBytes ||
		strings.ContainsFunc(header, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return errSignature
	}
	var timestamp string
	var signatures [][]byte
	for field := range strings.SplitSeq(header, ",") {
		name, value, ok := strings.Cut(strings.Trim(field, " "), "=")
		if !ok || name == "" || value == "" || strings.Contains(name, " ") {
			return errSignature
		}
		switch name {
		case "t":
			if timestamp != "" || value[0] < '0' || value[0] > '9' {
				return errSignature
			}
			timestamp = value
		case "v1":
			if len(value) != sha256.Size*2 {
				return errSignature
			}
			mac, err := hex.DecodeString(value)
			if err != nil {
				return errSignature
			}
			signatures = append(signatures, mac)
		}
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	earliest := now.Add(-signatureTolerance)
	if err != nil || len(signatures) == 0 || seconds < earliest.Unix() ||
		(seconds == earliest.Unix() && earliest.Nanosecond() > 0) ||
		seconds > now.Add(signatureTolerance).Unix() {
		return errSignature
	}

	matched := 0
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(timestamp + "."))
		_, _ = mac.Write(payload)
		expected := mac.Sum(nil)
		for _, signature := range signatures {
			matched |= subtle.ConstantTimeCompare(expected, signature)
		}
	}
	if matched == 0 {
		return errSignature
	}
	return nil
}
