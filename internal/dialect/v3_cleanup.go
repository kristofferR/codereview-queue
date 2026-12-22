package dialect

import "strings"

// V3Reused reports a comment the bot comes back to: it edits the comment in
// place, or keeps the state of its review in it. Deleting one would break the
// bot's next review, so it can only be minimized. Among known bots only
// Codex's plain receipts are written once and never read again.
func V3Reused(login, body string) bool {
	login = strings.ToLower(login)
	if login == CodexBotLogin {
		return strings.Contains(body, "<!-- codex-review-state:") || strings.Contains(body, "<!-- codex-pull-request-review-summary -->")
	}
	for _, source := range V3Sources() {
		if source.Login == login {
			return true
		}
	}
	return false
}
