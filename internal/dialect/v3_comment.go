package dialect

import "time"

// CommentReview is a finished review that a bot published as an ordinary
// issue comment naming the full commit it covers. The zero value means the
// comment could not be read as one.
type CommentReview struct {
	Head      string
	Result    string    // clean, findings, unavailable, or empty without a verdict
	Completed time.Time // the run's own date, rounded down to the minute, or zero
	Findings  []Finding // only Title, Path and Line are set, and Severity if the comment names it
	// Complete says that Findings covers everything the comment calls open.
	// Only then does a missing finding mean that the bot closed it.
	Complete bool
}

// V3CommentReview reads the current result only. Bots edit these comments in
// place, so anything they keep about earlier runs is ignored.
func V3CommentReview(login, body string) CommentReview {
	switch login {
	case QodoLogin, QodoOSSLogin:
		return qodoReview(body)
	case CodzeeLogin:
		return codzeeReview(body)
	case PantoLogin:
		return pantoReview(body)
	}
	return CommentReview{}
}

// vendorNotice explains a refusal that names no commit. accountOut reports
// that the whole account cannot review, rather than one author or request.
func vendorNotice(login, body string) (text string, accountOut bool) {
	switch login {
	case QodoLogin, QodoOSSLogin:
		return qodoNotice(body)
	case CodzeeLogin:
		return codzeeNotice(body)
	case GitarLogin:
		return gitarNotice(body)
	case PantoLogin:
		return pantoNotice(body), false
	}
	return "", false
}
