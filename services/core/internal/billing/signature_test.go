package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"
)

func testMAC(timestamp string, body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(append([]byte(timestamp+"."), body...))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func testSignature(body []byte, secret string, at time.Time) string {
	timestamp := fmt.Sprint(at.Unix())
	return "t=" + timestamp + ",v1=" + testMAC(timestamp, body, secret)
}

func TestVerifySignature(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte("{ \"x\": 1 }\n")
	header := testSignature(body, "old", now)
	for _, tc := range []struct {
		name, header string
		body         []byte
		secrets      []string
		valid        bool
	}{
		{"rotation with old match", header + ",v1=" + testMAC("1800000000", body, "other"), body, []string{"new", "old"}, true},
		{"rotation with new match", header + ", v1=" + testMAC("1800000000", body, "new") + ",v0=fake,secret=redacted,extra=debug", body, []string{"new"}, true},
		{"past boundary", testSignature(body, "old", now.Add(-5*time.Minute)), body, []string{"old"}, true},
		{"future boundary", testSignature(body, "old", now.Add(5*time.Minute)), body, []string{"old"}, true},
		{"too old", testSignature(body, "old", now.Add(-301*time.Second)), body, []string{"old"}, false},
		{"too far ahead", testSignature(body, "old", now.Add(301*time.Second)), body, []string{"old"}, false},
		{"altered", header, []byte("{\"x\":1}"), []string{"old"}, false},
		{"retired", header, body, []string{"new"}, false},
		{"empty secret", testSignature(body, "", now), body, []string{""}, false},
		{"empty", "", body, []string{"old"}, false},
		{"missing v1", "t=1800000000,v0=" + testMAC("1800000000", body, "old"), body, []string{"old"}, false},
		{"missing timestamp", "v1=" + testMAC("1800000000", body, "old"), body, []string{"old"}, false},
		{"duplicate timestamp", header + ",t=1800000000", body, []string{"old"}, false},
		{"bad field", header + ",garbage", body, []string{"old"}, false},
		{"control characters", header + ",extra=a\tb", body, []string{"old"}, false},
		{"bad hex", header + ",v1=" + strings.Repeat("z", 64), body, []string{"old"}, false},
		{"wrong MAC length", header + ",v1=aa", body, []string{"old"}, false},
		{"empty timestamp", "t=,v1=" + testMAC("", body, "old"), body, []string{"old"}, false},
		{"overflow", "t=999999999999999999999999,v1=" + testMAC("1800000000", body, "old"), body, []string{"old"}, false},
		{"oversized header", header + ",debug=" + strings.Repeat("a", MaxSignatureBytes), body, []string{"old"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := VerifySignature(tc.body, tc.header, tc.secrets, now); (err == nil) != tc.valid {
				t.Fatalf("VerifySignature = %v, want valid=%v", err, tc.valid)
			}
		})
	}
}
