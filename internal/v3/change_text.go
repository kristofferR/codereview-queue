package v3

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
)

// ChangeText is a subscription model's account of one commit's diff. It only
// ever appears in the report of that commit, under the model's name. It has
// no say in any decision.
type ChangeText struct {
	Target
	BaseBranch string   `json:"base_branch"`
	Model      string   `json:"model"` // full display name, for the attribution
	Before     string   `json:"before"`
	After      string   `json:"after"`
	Points     []string `json:"points,omitempty"`
	Seen       int      `json:"seen"` // changed files the model saw, of Files
	Files      int      `json:"files"`
}

const (
	maxChangeText   = 600
	maxChangePoint  = 240
	maxChangePoints = 6
)

// Validate bounds what an untrusted diff can make a model say.
func (t ChangeText) Validate() error {
	plain := func(s string, limit int) bool {
		return strings.TrimSpace(s) != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit && !strings.ContainsFunc(s, unicode.IsControl)
	}
	if note, err := summary.Note(t.Model, ""); err != nil || note == "" {
		return errors.New("a change description needs the model's full name")
	}
	if !plain(t.Before, maxChangeText) || !plain(t.After, maxChangeText) || len(t.Points) > maxChangePoints {
		return errors.New("a change description needs a short, plain before and after")
	}
	if t.Seen < 1 || t.Seen > t.Files {
		return errors.New("a change description needs the number of files it is based on")
	}
	for _, point := range t.Points {
		if !plain(point, maxChangePoint) {
			return errors.New("a change description needs short, plain points")
		}
	}
	return nil
}

func (s *State) checkChangeText(t ChangeText, version uint8) error {
	if version < 21 {
		return errors.New("change descriptions require journal version 21 or later")
	}
	j := s.Jobs[t.Key()]
	if j == nil || j.Unverified || j.Pull.Closed || j.Pull.Target != t.Target || j.Pull.BaseBranch != t.BaseBranch {
		return errors.New("the pull request has moved on from the described commit")
	}
	return t.Validate()
}

// Described returns the text for exactly the commit and base under review.
func (j *Job) Described() *ChangeText {
	if t := j.changeText; t != nil && t.Target == j.Pull.Target && t.BaseBranch == j.Pull.BaseBranch {
		return t
	}
	return nil
}
