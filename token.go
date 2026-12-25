package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

var errBadToken = coded{code: "bad-token", text: "bad token"}

// Token is what the app's server signs for one user: base64url(json) + "." + base64url(hmac-sha256).
type Token struct {
	User    string    `json:"user"`
	Read    []string  `json:"read"`
	Write   []string  `json:"write"`
	Expires time.Time `json:"expires"`
}

func parseToken(secret []byte, text string) (Token, error) {
	var t Token
	body, sum, _ := strings.Cut(text, ".")
	if got, err := base64.RawURLEncoding.DecodeString(sum); err != nil || !hmac.Equal(got, sign(secret, body)) {
		return t, errBadToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &t) != nil {
		return t, errBadToken
	}
	if t.User == "" {
		return t, coded{code: "bad-token", text: "token has no user"}
	}
	return t, nil
}

func sign(secret []byte, body string) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}

// allowed reports whether one of the paths is the given one or a parent of it. "/" is a parent of everything.
func allowed(paths []string, path string) bool {
	for _, p := range paths {
		if strings.HasPrefix(p, "/") && strings.HasPrefix(path+"/", strings.TrimSuffix(p, "/")+"/") {
			return true
		}
	}
	return false
}
