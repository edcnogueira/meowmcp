package whatsappservice

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jamillosantos/logctx"
	"go.uber.org/zap"

	"github.com/edcnogueira/meowmcp/internal/domain"
)

const sendRuleVersion = "v1"

// A placeholder value is short plain text (numbers, times, dates, words): never a link's query or a free sentence.
const placeholderValue = `[0-9A-Za-z /:.,-]{1,40}`

var (
	sendRuleIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	placeholder       = regexp.MustCompile(`\{[A-Za-z_][A-Za-z0-9_]*\}`)
)

type SendRulesRepository interface {
	AddRule(ctx context.Context, rule domain.SendRule) error
	ListRules(ctx context.Context) ([]domain.SendRule, error)
	RevokeRule(ctx context.Context, id string, at time.Time) error
	ReserveUse(ctx context.Context, id string) (bool, error)
	ReleaseUse(ctx context.Context, id string) error
	LogUse(ctx context.Context, use domain.SendRuleUse) error
}

// SignSendRule signs a rule with the send approval secret, like MintApproval but under its own prefix so a rule
// signature can never pass as a send token. The template is signed through its digest: it may hold newlines.
func SignSendRule(secret []byte, rule domain.SendRule) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(strings.Join([]string{
		"meowmcp-rule-" + sendRuleVersion,
		rule.ID,
		rule.Recipient,
		TextDigest(rule.Template),
		strconv.FormatInt(rule.ValidFrom.Unix(), 10),
		strconv.FormatInt(rule.ValidUntil.Unix(), 10),
		strconv.Itoa(rule.MaxSends),
		strconv.FormatInt(rule.CreatedAt.Unix(), 10),
	}, "\n")))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// SendRuleStatus is active, pending (before valid_from), expired, exhausted or revoked.
func SendRuleStatus(rule domain.SendRule, now time.Time) string {
	switch {
	case !rule.RevokedAt.IsZero():
		return "revoked"
	case !now.Before(rule.ValidUntil):
		return "expired"
	case rule.Used >= rule.MaxSends:
		return "exhausted"
	case now.Before(rule.ValidFrom):
		return "pending"
	}
	return "active"
}

func compileTemplate(template string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString(`\A`)
	last := 0
	for _, loc := range placeholder.FindAllStringIndex(template, -1) {
		b.WriteString(regexp.QuoteMeta(template[last:loc[0]]))
		b.WriteString(placeholderValue)
		last = loc[1]
	}
	b.WriteString(regexp.QuoteMeta(template[last:]))
	b.WriteString(`\z`)
	return regexp.Compile(b.String())
}

type sendRules struct {
	secret []byte
	repo   SendRulesRepository
	now    func() time.Time
}

func newSendRules(secret string, repo SendRulesRepository) *sendRules {
	if secret == "" || repo == nil {
		return nil
	}
	return &sendRules{secret: []byte(secret), repo: repo, now: time.Now}
}

func (r *sendRules) validate(rule domain.SendRule) error {
	recipient, err := ApprovalRecipient(rule.Recipient)
	switch {
	case !sendRuleIDPattern.MatchString(rule.ID):
		return fmt.Errorf("%w: id must be 1-64 letters, digits, _ or -", domain.ErrSendRuleInvalid)
	case err != nil || recipient != rule.Recipient:
		return fmt.Errorf("%w: recipient must be a JID as the server normalizes it (e.g. 5511999998888@s.whatsapp.net)", domain.ErrSendRuleInvalid)
	case strings.TrimSpace(rule.Template) == "":
		return fmt.Errorf("%w: template is empty", domain.ErrSendRuleInvalid)
	case rule.MaxSends < 1:
		return fmt.Errorf("%w: max_sends must be at least 1", domain.ErrSendRuleInvalid)
	case rule.ValidFrom.IsZero() || rule.ValidUntil.IsZero() || rule.CreatedAt.IsZero():
		return fmt.Errorf("%w: valid_from, valid_until and created_at are required", domain.ErrSendRuleInvalid)
	case !rule.ValidUntil.After(rule.ValidFrom):
		return fmt.Errorf("%w: valid_until must be after valid_from", domain.ErrSendRuleInvalid)
	case !hmac.Equal([]byte(rule.Signature), []byte(SignSendRule(r.secret, rule))):
		return fmt.Errorf("%w: bad signature", domain.ErrSendRuleInvalid)
	}
	if _, err := compileTemplate(rule.Template); err != nil {
		return fmt.Errorf("%w: template: %v", domain.ErrSendRuleInvalid, err)
	}
	return nil
}

// match returns the active rules that allow text to recipient. Every stored rule is verified again, so a rule
// edited in the database (template, recipient, window or limit) stops counting.
func (r *sendRules) match(ctx context.Context, to, text string) ([]domain.SendRule, error) {
	recipient, err := ApprovalRecipient(to)
	if err != nil {
		return nil, err
	}
	rules, err := r.repo.ListRules(ctx)
	if err != nil {
		return nil, err
	}
	now := r.now()
	var matched []domain.SendRule
	for _, rule := range rules {
		if rule.Recipient != recipient || SendRuleStatus(rule, now) != "active" {
			continue
		}
		if err := r.validate(rule); err != nil {
			logctx.Warn(ctx, "ignoring send rule that fails verification", zap.String("rule_id", rule.ID), zap.Error(err))
			continue
		}
		if re, err := compileTemplate(rule.Template); err == nil && re.MatchString(text) {
			matched = append(matched, rule)
		}
	}
	return matched, nil
}

// reserve takes one send from the first matching rule; finish gives it back when WhatsApp did not take the
// message and logs the send otherwise. No match is ErrApprovalRequired, the same answer as a missing token.
func (r *sendRules) reserve(ctx context.Context, to, text string) (finish func(sent bool), err error) {
	if r == nil {
		return nil, domain.ErrApprovalRequired
	}
	rules, err := r.match(ctx, to, text)
	if err != nil {
		return nil, err
	}
	for _, rule := range rules {
		ok, err := r.repo.ReserveUse(ctx, rule.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // revoked or used up since it was listed
		}
		return func(sent bool) {
			if !sent {
				if err := r.repo.ReleaseUse(ctx, rule.ID); err != nil {
					logctx.Error(ctx, "failed to release send rule use", zap.String("rule_id", rule.ID), zap.Error(err))
				}
				return
			}
			use := domain.SendRuleUse{RuleID: rule.ID, Recipient: rule.Recipient, TextSHA256: TextDigest(text), SentAt: r.now()}
			if err := r.repo.LogUse(ctx, use); err != nil {
				logctx.Error(ctx, "failed to log send rule use", zap.String("rule_id", rule.ID), zap.Error(err))
			}
			logctx.Info(ctx, "message sent under send rule",
				zap.String("rule_id", rule.ID), zap.String("recipient", rule.Recipient), zap.String("text_sha256", use.TextSHA256))
		}, nil
	}
	return nil, domain.ErrApprovalRequired
}

func (s *Service) AddSendRule(ctx context.Context, rule domain.SendRule) (domain.SendRule, error) {
	if s.sendRules == nil {
		return domain.SendRule{}, domain.ErrSendRulesOff
	}
	rule.Used, rule.RevokedAt = 0, time.Time{}
	if err := s.sendRules.validate(rule); err != nil {
		return domain.SendRule{}, err
	}
	if !rule.ValidUntil.After(s.sendRules.now()) {
		return domain.SendRule{}, fmt.Errorf("%w: valid_until is in the past", domain.ErrSendRuleInvalid)
	}
	if err := s.sendRules.repo.AddRule(ctx, rule); err != nil {
		return domain.SendRule{}, err
	}
	logctx.Info(ctx, "send rule added", zap.String("rule_id", rule.ID), zap.String("recipient", rule.Recipient),
		zap.Time("valid_until", rule.ValidUntil), zap.Int("max_sends", rule.MaxSends))
	return rule, nil
}

func (s *Service) ListSendRules(ctx context.Context) ([]domain.SendRule, error) {
	if s.sendRules == nil {
		return nil, domain.ErrSendRulesOff
	}
	return s.sendRules.repo.ListRules(ctx)
}

func (s *Service) RevokeSendRule(ctx context.Context, id string) error {
	if s.sendRules == nil {
		return domain.ErrSendRulesOff
	}
	if err := s.sendRules.repo.RevokeRule(ctx, id, s.sendRules.now()); err != nil {
		return err
	}
	logctx.Info(ctx, "send rule revoked", zap.String("rule_id", id))
	return nil
}

// MatchSendRule tells the client whether send_message(to, text) would go out under a rule without a token, so
// it can skip asking the user. Sending checks again.
func (s *Service) MatchSendRule(ctx context.Context, to, text string) (domain.SendRule, bool, error) {
	if s.sendRules == nil {
		return domain.SendRule{}, false, domain.ErrSendRulesOff
	}
	rules, err := s.sendRules.match(ctx, to, text)
	if err != nil || len(rules) == 0 {
		return domain.SendRule{}, false, err
	}
	return rules[0], true, nil
}
