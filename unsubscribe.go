package main

import (
	"bytes"
	"context"
	"net"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-msgauth/dkim"
)

func verifiedUnsubscribe(raw []byte, target string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return signedUnsubscribe(raw, target, func(domain string) ([]string, error) {
		return net.DefaultResolver.LookupTXT(ctx, domain)
	})
}

func signedUnsubscribe(raw []byte, target string, lookupTXT func(string) ([]string, error)) bool {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil || len(msg.Header["List-Unsubscribe"]) != 1 || len(msg.Header["List-Unsubscribe-Post"]) != 1 {
		return false
	}
	link, oneClick := unsubscribeLink(msg.Header.Get("List-Unsubscribe"), msg.Header.Get("List-Unsubscribe-Post"))
	if !oneClick || link != target {
		return false
	}
	opts := &dkim.VerifyOptions{LookupTXT: lookupTXT, MaxVerifications: 4}
	results, err := dkim.VerifyWithOptions(bytes.NewReader(raw), opts)
	if err != nil {
		return false
	}
	for _, v := range results {
		if v.Err != nil {
			continue
		}
		has := func(key string) bool {
			return slices.ContainsFunc(v.HeaderKeys, func(header string) bool { return strings.EqualFold(header, key) })
		}
		if has("List-Unsubscribe") && has("List-Unsubscribe-Post") {
			return true
		}
	}
	return false
}
