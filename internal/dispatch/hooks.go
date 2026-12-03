package dispatch

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/workflow"
)

// SignatureHeader carries the HMAC-SHA256 of a hook's body: "sha256=<hex>".
const SignatureHeader = "X-Daftpunk-Signature"

// HookSecret is the secret an external system signs hooks for one attempt with. It is derived
// from the server's signing key, so it is never stored and works only for that attempt.
func HookSecret(key []byte, attempt string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("hook:" + attempt))
	return hex.EncodeToString(mac.Sum(nil))
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Hooks receives signed inbound requests: the webhook a gate waits for, and the callback an
// external phase waits for. The request must be signed with the attempt's secret, and the attempt
// must be current; anything else is refused.
type Hooks struct {
	Pool   *pgxpool.Pool
	Engine *workflow.Engine
	Key    func() []byte
	Kick   func()
}

func (h *Hooks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	attempt := r.PathValue("attemptId")
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !hmac.Equal([]byte(r.Header.Get(SignatureHeader)), []byte(sign(HookSecret(h.Key(), attempt), body))) {
		http.Error(w, "missing or wrong "+SignatureHeader, http.StatusUnauthorized)
		return
	}
	var ticket, key string
	var raw []byte
	err = h.Pool.QueryRow(r.Context(), `SELECT t.id::text, t.current_phase, v.phases FROM tickets t
		JOIN workflow_versions v ON v.id = t.workflow_version_id WHERE t.phase_attempt_id::text = $1`, attempt).Scan(&ticket, &key, &raw)
	if err != nil {
		http.Error(w, "that attempt is not waiting for a hook", http.StatusConflict)
		return
	}
	var phases []workflow.Phase
	_ = json.Unmarshal(raw, &phases)
	var phase workflow.Phase
	for _, p := range phases {
		if p.Key == key {
			phase = p
		}
	}
	var parsed any
	if json.Unmarshal(body, &parsed) != nil {
		parsed = strings.TrimSpace(string(body))
	}
	signalKey, value := "", any(nil)
	switch {
	case phase.Type == "gate" && hasCondition(phase, "webhook"):
		signalKey, value = "webhook", map[string]any{"receivedAt": time.Now().UTC(), "body": parsed}
	case phase.Type == "external" && phase.External != nil && phase.External.Mode == "callback":
		var cb struct {
			Status string         `json:"status"`
			Output map[string]any `json:"output"`
			Reason string         `json:"reason"`
		}
		if json.Unmarshal(body, &cb) != nil || (cb.Status != "succeeded" && cb.Status != "failed") {
			http.Error(w, `a callback body is {"status": "succeeded" or "failed", "output": {...}, "reason": "..."}`, http.StatusBadRequest)
			return
		}
		signalKey, value = "callback", map[string]any{"status": cb.Status, "output": cb.Output, "reason": cb.Reason,
			"receivedAt": time.Now().UTC()}
	default:
		http.Error(w, "that attempt is not waiting for a hook", http.StatusConflict)
		return
	}
	ok, err := h.Engine.Signal(r.Context(), ticket, attempt, signalKey, value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "that attempt is no longer current", http.StatusConflict)
		return
	}
	if h.Kick != nil {
		h.Kick()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"received":true}`))
}

func hasCondition(p workflow.Phase, kind string) bool {
	for _, c := range p.Conditions {
		if c.Type == kind {
			return true
		}
	}
	return false
}
