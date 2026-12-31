package redaction

import "testing"

func TestUploadSecrets(t *testing.T) {
	p, err := New(Config{CustomPatterns: []string{"forbidden"}}, []string{"test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	const offsets = "%PDF-1.4\nxref\n0000000199 00000 n \n"
	if p.ContainsUploadSecret([]byte(offsets)) {
		t.Fatal("PDF cross-reference false positive")
	}
	for _, v := range []string{"4111111111111111", "api_key=key123", "test-secret", "forbidden", "-----BEGIN PRIVATE KEY-----"} {
		if !p.ContainsUploadSecret([]byte(offsets + v + "\x00")) {
			t.Fatal("missed sensitive content")
		}
	}
}
