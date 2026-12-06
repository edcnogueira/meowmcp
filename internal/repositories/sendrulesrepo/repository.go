package sendrulesrepo

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"

	"github.com/edcnogueira/meowmcp/internal/domain"
	"github.com/edcnogueira/meowmcp/internal/repositories/messagesrepo"
)

const schema = `CREATE TABLE IF NOT EXISTS send_rules (
	id          TEXT PRIMARY KEY,
	recipient   TEXT NOT NULL,
	template    TEXT NOT NULL,
	valid_from  INTEGER NOT NULL,
	valid_until INTEGER NOT NULL,
	max_sends   INTEGER NOT NULL,
	created_at  INTEGER NOT NULL,
	signature   TEXT NOT NULL,
	used        INTEGER NOT NULL DEFAULT 0,
	revoked_at  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS send_rule_uses (
	rule_id     TEXT NOT NULL,
	recipient   TEXT NOT NULL,
	text_sha256 TEXT NOT NULL,
	sent_at     INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS send_rule_uses_rule ON send_rule_uses (rule_id, sent_at);`

type Repository struct {
	db *sql.DB
}

func Open(ctx context.Context, path string) (*Repository, error) {
	db, err := sql.Open("sqlite", messagesrepo.DSN(path))
	if err != nil {
		return nil, fmt.Errorf("failed to open send rules database: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to create send rules schema: %w", err)
	}
	return &Repository{db: db}, nil
}

func (r *Repository) Close() error {
	return r.db.Close()
}

func (r *Repository) AddRule(ctx context.Context, rule domain.SendRule) error {
	res, err := r.db.ExecContext(ctx, `INSERT INTO send_rules
		(id, recipient, template, valid_from, valid_until, max_sends, created_at, signature, used, revoked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		rule.ID, rule.Recipient, rule.Template, rule.ValidFrom.Unix(), rule.ValidUntil.Unix(), rule.MaxSends,
		rule.CreatedAt.Unix(), rule.Signature, rule.Used, unixOrZero(rule.RevokedAt))
	if err != nil {
		return fmt.Errorf("failed to store send rule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.ErrSendRuleExists
	}
	return nil
}

func (r *Repository) ListRules(ctx context.Context) ([]domain.SendRule, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, recipient, template, valid_from, valid_until, max_sends, created_at,
		signature, used, revoked_at FROM send_rules ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("failed to list send rules: %w", err)
	}
	defer rows.Close()
	var rules []domain.SendRule
	for rows.Next() {
		var (
			rule                                    domain.SendRule
			validFrom, validUntil, created, revoked int64
		)
		if err := rows.Scan(&rule.ID, &rule.Recipient, &rule.Template, &validFrom, &validUntil, &rule.MaxSends, &created,
			&rule.Signature, &rule.Used, &revoked); err != nil {
			return nil, fmt.Errorf("failed to read send rule: %w", err)
		}
		rule.ValidFrom, rule.ValidUntil, rule.CreatedAt = time.Unix(validFrom, 0), time.Unix(validUntil, 0), time.Unix(created, 0)
		if revoked != 0 {
			rule.RevokedAt = time.Unix(revoked, 0)
		}
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}

// RevokeRule marks the rule revoked; revoking it again keeps the first revocation time.
func (r *Repository) RevokeRule(ctx context.Context, id string, at time.Time) error {
	res, err := r.db.ExecContext(ctx, `UPDATE send_rules SET revoked_at = CASE WHEN revoked_at = 0 THEN ? ELSE revoked_at END
		WHERE id = ?`, at.Unix(), id)
	if err != nil {
		return fmt.Errorf("failed to revoke send rule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.ErrSendRuleNotFound
	}
	return nil
}

// ReserveUse takes one send from the rule, atomically, unless it is revoked or used up.
func (r *Repository) ReserveUse(ctx context.Context, id string) (bool, error) {
	res, err := r.db.ExecContext(ctx, `UPDATE send_rules SET used = used + 1
		WHERE id = ? AND revoked_at = 0 AND used < max_sends`, id)
	if err != nil {
		return false, fmt.Errorf("failed to reserve send rule use: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *Repository) ReleaseUse(ctx context.Context, id string) error {
	if _, err := r.db.ExecContext(ctx, `UPDATE send_rules SET used = used - 1 WHERE id = ? AND used > 0`, id); err != nil {
		return fmt.Errorf("failed to release send rule use: %w", err)
	}
	return nil
}

func (r *Repository) LogUse(ctx context.Context, use domain.SendRuleUse) error {
	if _, err := r.db.ExecContext(ctx, `INSERT INTO send_rule_uses (rule_id, recipient, text_sha256, sent_at) VALUES (?, ?, ?, ?)`,
		use.RuleID, use.Recipient, use.TextSHA256, use.SentAt.Unix()); err != nil {
		return fmt.Errorf("failed to log send rule use: %w", err)
	}
	return nil
}

func (r *Repository) ListUses(ctx context.Context, ruleID string) ([]domain.SendRuleUse, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT rule_id, recipient, text_sha256, sent_at FROM send_rule_uses
		WHERE rule_id = ? ORDER BY sent_at, rowid`, ruleID)
	if err != nil {
		return nil, fmt.Errorf("failed to list send rule uses: %w", err)
	}
	defer rows.Close()
	var uses []domain.SendRuleUse
	for rows.Next() {
		var (
			use    domain.SendRuleUse
			sentAt int64
		)
		if err := rows.Scan(&use.RuleID, &use.Recipient, &use.TextSHA256, &sentAt); err != nil {
			return nil, fmt.Errorf("failed to read send rule use: %w", err)
		}
		use.SentAt = time.Unix(sentAt, 0)
		uses = append(uses, use)
	}
	return uses, rows.Err()
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
