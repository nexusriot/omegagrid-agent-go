package memory

import (
	"database/sql"
	"time"
)

// LLM usage ledger.
//
// agent_runs totals tokens per run, but not every completion belongs to a
// run (fact extraction, session titles, scheduled prompts' helpers), and the
// opencode Go subscription meters something tokens do not show: each
// response's usage.opencode.allowance. One row per completion lets /api/status
// sum that allowance over the plan's 5-hour, weekly and monthly windows.

const llmUsageSchema = `
CREATE TABLE IF NOT EXISTS llm_usage (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	ts                REAL    NOT NULL,
	model             TEXT    NOT NULL DEFAULT '',
	prompt_tokens     INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	allowance         REAL    NOT NULL DEFAULT 0,
	list_cost         REAL    NOT NULL DEFAULT 0,
	billing_source    TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_llm_usage_ts ON llm_usage(ts);
`

// llmUsageRetention outlasts the longest window reported (30 days).
const llmUsageRetention = 45 * 24 * time.Hour

func initLLMUsageTable(db *sql.DB) error {
	if _, err := db.Exec(llmUsageSchema); err != nil {
		return err
	}
	_, _ = db.Exec(`DELETE FROM llm_usage WHERE ts < ?`, nowSec()-llmUsageRetention.Seconds())
	return nil
}

// LLMUsage is one completion's reported usage.
type LLMUsage struct {
	TS               float64 // unix seconds; 0 means now
	Model            string
	PromptTokens     int64
	CompletionTokens int64
	Allowance        float64
	ListCost         float64
	BillingSource    string
}

// AddLLMUsage appends one completion to the ledger.
func (c *Client) AddLLMUsage(u LLMUsage) error {
	if u.TS == 0 {
		u.TS = nowSec()
	}
	_, err := c.hist.db.Exec(`INSERT INTO llm_usage
		(ts,model,prompt_tokens,completion_tokens,allowance,list_cost,billing_source)
		VALUES (?,?,?,?,?,?,?)`,
		u.TS, u.Model, u.PromptTokens, u.CompletionTokens, u.Allowance, u.ListCost, u.BillingSource)
	return err
}

// UsageTotals is the ledger summed over one window.
type UsageTotals struct {
	Calls            int64   `json:"calls"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Allowance        float64 `json:"allowance"`
	ListCost         float64 `json:"list_cost"`
}

// LLMUsageSince sums the ledger from since (unix seconds) to now.
func (c *Client) LLMUsageSince(since float64) (UsageTotals, error) {
	var t UsageTotals
	err := c.hist.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(allowance),0), COALESCE(SUM(list_cost),0) FROM llm_usage WHERE ts >= ?`, since).
		Scan(&t.Calls, &t.PromptTokens, &t.CompletionTokens, &t.Allowance, &t.ListCost)
	return t, err
}
