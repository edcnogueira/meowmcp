package mcptransport

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/edcnogueira/meowmcp/internal/domain"
	"github.com/edcnogueira/meowmcp/internal/service/whatsappservice"
)

// The send rules API is plain HTTP next to /mcp, never an MCP tool: the agent cannot reach it through its tools,
// and adding a rule needs a signature only the user's client can make.

type sendRuleJSON struct {
	ID         string `json:"id"`
	To         string `json:"to"`
	Template   string `json:"template"`
	ValidFrom  int64  `json:"valid_from"`
	ValidUntil int64  `json:"valid_until"`
	MaxSends   int    `json:"max_sends"`
	CreatedAt  int64  `json:"created_at"`
	Signature  string `json:"signature,omitempty"`
	Used       int    `json:"used"`
	RevokedAt  int64  `json:"revoked_at,omitempty"`
	Status     string `json:"status,omitempty"`
}

func toSendRuleJSON(rule domain.SendRule, now time.Time) sendRuleJSON {
	out := sendRuleJSON{
		ID:         rule.ID,
		To:         rule.Recipient,
		Template:   rule.Template,
		ValidFrom:  rule.ValidFrom.Unix(),
		ValidUntil: rule.ValidUntil.Unix(),
		MaxSends:   rule.MaxSends,
		CreatedAt:  rule.CreatedAt.Unix(),
		Used:       rule.Used,
		Status:     whatsappservice.SendRuleStatus(rule, now),
	}
	if !rule.RevokedAt.IsZero() {
		out.RevokedAt = rule.RevokedAt.Unix()
	}
	return out
}

func (t *Transport) sendRulesHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /send-rules", func(w http.ResponseWriter, r *http.Request) {
		rules, err := t.service.ListSendRules(r.Context())
		if err != nil {
			writeRuleError(w, err)
			return
		}
		now := time.Now()
		out := make([]sendRuleJSON, 0, len(rules))
		for _, rule := range rules {
			out = append(out, toSendRuleJSON(rule, now))
		}
		writeJSON(w, http.StatusOK, map[string]any{"rules": out})
	})
	mux.HandleFunc("POST /send-rules", func(w http.ResponseWriter, r *http.Request) {
		var in sendRuleJSON
		if !readJSON(w, r, &in) {
			return
		}
		rule, err := t.service.AddSendRule(r.Context(), domain.SendRule{
			ID:         in.ID,
			Recipient:  in.To,
			Template:   in.Template,
			ValidFrom:  unixTime(in.ValidFrom),
			ValidUntil: unixTime(in.ValidUntil),
			MaxSends:   in.MaxSends,
			CreatedAt:  unixTime(in.CreatedAt),
			Signature:  in.Signature,
		})
		if err != nil {
			writeRuleError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, toSendRuleJSON(rule, time.Now()))
	})
	mux.HandleFunc("DELETE /send-rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := t.service.RevokeSendRule(r.Context(), r.PathValue("id")); err != nil {
			writeRuleError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revoked": r.PathValue("id")})
	})
	mux.HandleFunc("POST /send-rules/match", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			To   string `json:"to"`
			Text string `json:"text"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		rule, ok, err := t.service.MatchSendRule(r.Context(), in.To, in.Text)
		if err != nil {
			writeRuleError(w, err)
			return
		}
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"matched": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"matched": true, "rule_id": rule.ID})
	})
	return mux
}

func unixTime(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return false
	}
	return true
}

func writeRuleError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, domain.ErrSendRuleInvalid), errors.Is(err, domain.ErrInvalidRecipient):
		status = http.StatusBadRequest
	case errors.Is(err, domain.ErrSendRuleExists):
		status = http.StatusConflict
	case errors.Is(err, domain.ErrSendRuleNotFound):
		status = http.StatusNotFound
	case errors.Is(err, domain.ErrSendRulesOff):
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
