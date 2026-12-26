package models

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
)

type Header interface {
	Get(key string) string
}

func WebhookVerified(h Header, body []byte, secret string) bool {
	if secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	for _, sig := range []string{strings.TrimPrefix(h.Get("X-Hub-Signature-256"), "sha256="), h.Get("X-Gitea-Signature"), h.Get("X-Forgejo-Signature")} {
		if sig != "" && subtle.ConstantTimeCompare([]byte(strings.ToLower(sig)), []byte(expected)) == 1 {
			return true
		}
	}
	for _, token := range []string{h.Get("X-Gitlab-Token"), h.Get("X-Houston-Token")} {
		if token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1 {
			return true
		}
	}
	return false
}

type CheckArgs struct {
	ProjectID int64 `json:"project_id"`
}
