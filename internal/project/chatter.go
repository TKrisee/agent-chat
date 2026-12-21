package project

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TKrisee/agent-chat/internal/store"
)

type chatterKey struct{}

type workerChatter struct {
	engine    *Engine
	state     *projectState
	part      string
	author    store.Author
	mode      string
	last      time.Time
	lastWords map[string]bool
	muted     atomic.Bool
	steered   atomic.Bool
}

func (e *Engine) chatterMode(ctx context.Context, principal string) string {
	prefs, err := e.cfg.Store.Settings(ctx, principal)
	if err != nil {
		return "templated"
	}
	if prefs.Chatter == "" {
		return "chatty"
	}
	return prefs.Chatter
}

var chatterFile = regexp.MustCompile(`(?i)\b[[:alnum:]_-]+\.(?:js|mjs|cjs|jsx|ts|tsx|html|css|go|py|json|yaml|toml|md|log)\b`)

var chatterEmail = regexp.MustCompile(`(?i)[[:alnum:]._%+-]+@[[:alnum:].-]+\.[[:alpha:]]{2,}`)

func plainChatter(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > 160 || strings.ContainsAny(text, "\r\n/\\`<>$") || chatterFile.MatchString(text) || chatterEmail.MatchString(text) {
		return ""
	}
	lower := " " + strings.ToLower(text)
	for _, prefix := range []string{" npm ", " node ", " go test ", " go run ", " python3 ", " cat ", " grep ", " cd "} {
		if strings.HasPrefix(lower, prefix) {
			return ""
		}
	}
	for _, marker := range []string{" command", " stdout", " stderr", " exit code", " run npm", " run go ", " run node", " token", " api key", " password", " secret", " access code", " verification code", " one-time code", " login code", " credential", " recovery code", " passcode", "git ", "curl ", "http:", "https:"} {
		if strings.Contains(lower, marker) {
			return ""
		}
	}
	if first, _, found := strings.Cut(text, ". "); found {
		return first + "."
	}
	return text
}

func (e *Engine) sendChatter(ctx context.Context, s *projectState, partID, key, text string, author store.Author) {
	if ctx.Err() != nil {
		return
	}
	_ = e.cfg.Store.SendChatter(ctx, s.RequesterID, store.PartMessageInput{
		ProjectID: s.ProjectID, PartID: partID, ClientID: key, Text: text, Author: author,
	})
}

func leadAuthor(s *projectState) store.Author {
	return store.Author{ID: "lead:" + s.ProjectID, Name: "Lead", Kind: "lead"}
}

var internalProgress = regexp.MustCompile(`(?i)\b(?:tdd|project brief|behavior-testing skills?|behaviour-testing skills?|read the brief|read the instructions)\b`)

type progressNote struct {
	project, part string
	at            time.Time
	words         map[string]bool
}

func chatterWords(text string) map[string]bool {
	words := make(map[string]bool)
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		words[word] = true
	}
	return words
}

func similarProgress(a, b map[string]bool) bool {
	common := 0
	for word := range a {
		if b[word] {
			common++
		}
	}
	return common > 0 && common*5 >= max(len(a), len(b))*4
}

func (e *Engine) acceptProgress(note progressNote) bool {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	for _, recent := range e.recentProgress {
		if recent.project == note.project && recent.part != note.part && note.at.Sub(recent.at) < time.Minute &&
			similarProgress(note.words, recent.words) {
			return false
		}
	}
	const limit = 64
	if len(e.recentProgress) == limit {
		copy(e.recentProgress, e.recentProgress[1:])
		e.recentProgress = e.recentProgress[:limit-1]
	}
	e.recentProgress = append(e.recentProgress, note)
	return true
}

var sentenceBoundary = regexp.MustCompile(`[.!?](?:[\t\r\n ]|$)`)

func firstChatterSentence(text string) string {
	text = strings.TrimSpace(text)
	if boundary := sentenceBoundary.FindStringIndex(text); boundary != nil {
		return text[:boundary[0]+1]
	}
	return text
}

func (w *workerChatter) progress(ctx context.Context, raw string) {
	now := time.Now()
	if w.mode != "chatty" || w.muted.Load() || !w.last.IsZero() && now.Sub(w.last) < 2*time.Minute {
		return
	}
	if text := plainChatter(raw); text != "" && !internalProgress.MatchString(raw) {
		words := chatterWords(text)
		if similarProgress(words, w.lastWords) || !w.engine.acceptProgress(progressNote{project: w.state.ProjectID, part: w.part, at: now, words: words}) {
			return
		}
		w.last, w.lastWords = now, words
		key := fmt.Sprintf("chatter:progress:%s:%d", w.part, now.Unix()/120)
		w.engine.sendChatter(ctx, w.state, w.part, key, text, w.author)
	}
}

func (e *Engine) workerSettled(ctx context.Context, s *projectState, partID string, author store.Author, summary string, passed bool, revision int) {
	if author.Name == "" {
		return
	}
	result, text := "stuck", "I couldn’t finish this part yet."
	if passed {
		result, text = "done", "I finished this part and its checks passed."
		for _, part := range s.Plan.Parts {
			if store.ProjectPartID(s.ProjectID, s.Plan.Milestone.Number, part.ID) == partID {
				title := strings.TrimSpace(part.Title)
				if safe := plainChatter(title); safe != "" && safe == title && utf8.RuneCountInString(title) <= 72 {
					text = "I finished “" + title + "” and its checks passed."
				}
				break
			}
		}
	}
	if passed && e.chatterMode(ctx, s.RequesterID) != "templated" {
		if plain := plainChatter(firstChatterSentence(summary)); plain != "" {
			text = plain
		}
	}
	e.sendChatter(ctx, s, partID, fmt.Sprintf("chatter:%s:%s:%d", result, partID, revision), text, author)
}
