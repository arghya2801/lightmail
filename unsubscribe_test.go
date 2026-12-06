package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
)

func TestSignedUnsubscribe(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const target = "https://example.test/unsubscribe"
	raw := "From: List <list@example.test>\r\nSubject: Test message\r\n" +
		"List-Unsubscribe: <" + target + ">\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n\r\nMessage body.\r\n"
	lookup := func(domain string) ([]string, error) {
		if domain != "test._domainkey.example.test" {
			t.Errorf("unexpected DNS query %q", domain)
			return nil, nil
		}
		return []string{"v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)}, nil
	}
	for _, test := range []struct {
		name string
		keys []string
		want bool
	}{
		{"both unsubscribe headers", []string{"From", "List-Unsubscribe", "List-Unsubscribe-Post"}, true},
		{"missing list header coverage", []string{"From", "List-Unsubscribe-Post"}, false},
		{"missing post header coverage", []string{"From", "List-Unsubscribe"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var signed bytes.Buffer
			if err := dkim.Sign(&signed, strings.NewReader(raw), &dkim.SignOptions{
				Domain: "example.test", Selector: "test", Signer: key, HeaderKeys: test.keys,
			}); err != nil {
				t.Fatal(err)
			}
			if got := signedUnsubscribe(signed.Bytes(), target, lookup); got != test.want {
				t.Fatalf("signed unsubscribe = %v, want %v", got, test.want)
			}
		})
	}
	if signedUnsubscribe([]byte(raw), target, lookup) {
		t.Fatal("accepted a message with no verified signature")
	}
}
