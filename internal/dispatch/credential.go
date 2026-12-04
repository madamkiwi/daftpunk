// Package dispatch runs Claude Code workers on ready ticket phases. It reacts to ticket events and
// reconciles every minute: it claims a ready agent phase by compare-and-swap, takes a Redis lease
// on the ticket, prepares the ticket's worktree, and runs the selected worker with a credential
// bound to that one phase attempt. The worker reports back only through daftpunk's tools at /mcp.
//
// Workers run in dry-run mode in this build: pushing and gh are blocked in their environment, so
// an implementing worker commits on its branch and submits the branch, never a pull request.
package dispatch

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Claims bind a worker credential to one ticket, project, role, and phase attempt. A planner
// credential is bound instead to one project, conversation, and turn (kept in Attempt).
type Claims struct {
	// Kind is "planner" for a command center turn, otherwise a dispatched worker.
	Kind         string `json:"kind,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Ticket       string `json:"ticket"`
	Project      string `json:"project"`
	Role         string `json:"role"`
	TaskType     string `json:"taskType"`
	Attempt      string `json:"attempt"`
	Expires      int64  `json:"exp"`
}

// CredentialLife is how long a worker credential is valid.
const CredentialLife = time.Hour

var ErrBadCredential = errors.New("worker credential is missing, malformed, forged, or expired")

var b64 = base64.RawURLEncoding

// Sign makes a credential: the claims and an HMAC-SHA256 of them under the server's signing key.
func Sign(key []byte, c Claims) string {
	body, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return b64.EncodeToString(body) + "." + b64.EncodeToString(mac.Sum(nil))
}

// Verify checks a credential's signature and expiry.
func Verify(key []byte, token string, now time.Time) (Claims, error) {
	var c Claims
	body64, sig64, ok := strings.Cut(token, ".")
	if !ok {
		return c, ErrBadCredential
	}
	body, err1 := b64.DecodeString(body64)
	sig, err2 := b64.DecodeString(sig64)
	if err1 != nil || err2 != nil {
		return c, ErrBadCredential
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return c, ErrBadCredential
	}
	if err := json.Unmarshal(body, &c); err != nil || c.Attempt == "" || (c.Ticket == "" && c.Kind != "planner") ||
		(c.Kind == "planner" && c.Conversation == "") {
		return c, ErrBadCredential
	}
	if now.Unix() >= c.Expires {
		return c, ErrBadCredential
	}
	return c, nil
}
