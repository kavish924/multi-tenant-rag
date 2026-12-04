package guard

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RedactionMarker replaces a redacted span.
const RedactionMarker = "[REDACTED]"

type pattern struct {
	name string
	re   *regexp.Regexp
}

// High-confidence secret and PII patterns (GRD-REQ-007). Every pattern must
// match only bytes accepted by isTokenByte: the streaming filter relies on
// that to never redact a token that is still arriving (see Output.check).
var secretPatterns = []pattern{
	{"aws_access_key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"google_api_key", regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}`)},
	{"github_token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}`)},
	{"slack_token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9\-]{10,}`)},
	{"api_secret_key", regexp.MustCompile(`\bsk-(?:ant-|proj-)?[A-Za-z0-9_\-]{20,}`)},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}`)},
	{"private_ipv4", regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})\b`)},
}

var emailPattern = pattern{"email", regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)}

// A private key block can be longer than the streaming window, so it
// cannot be redacted safely mid-stream: its header blocks the whole answer
// (GRD-AC-006, "Block if redaction is impossible mid-stream").
var privateKeyHeader = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)

// openKeyHeader is a header start that could still become privateKeyHeader.
// The run of capitals and spaces can be any length, so it is held back
// until it closes (see Redactor.Hold).
var openKeyHeader = regexp.MustCompile(`-----BEGIN [A-Z ]*\z`)

// holder is implemented by streaming stages whose match can span more text
// than the window. Hold returns the offset in text from which nothing may be
// released yet (len(text) when nothing needs holding). text is checked text:
// it ends at a token boundary.
type holder interface {
	Hold(text string) int
}

// Redactor replaces secret and PII patterns.
type Redactor struct {
	patterns []pattern
}

// NewRedactor builds the redactor; emails are redacted only when asked.
func NewRedactor(redactEmails bool) *Redactor {
	r := &Redactor{patterns: append([]pattern(nil), secretPatterns...)}
	if redactEmails {
		r.patterns = append(r.patterns, emailPattern)
	}
	return r
}

// Name implements Guard.
func (*Redactor) Name() string { return StageOutputRedact }

// Check implements Guard.
func (r *Redactor) Check(_ context.Context, text string) (Verdict, string, error) {
	if privateKeyHeader.MatchString(text) {
		return Block, "", nil
	}
	out, changed := text, false
	for _, p := range r.patterns {
		if p.re.MatchString(out) {
			out, changed = p.re.ReplaceAllString(out, RedactionMarker), true
		}
	}
	if changed {
		return Redact, out, nil
	}
	return Allow, text, nil
}

// Hold keeps an unfinished private key header, however long its padding,
// from being released before it can be matched.
func (*Redactor) Hold(text string) int {
	if loc := openKeyHeader.FindStringIndex(text); loc != nil {
		return loc[0]
	}
	return len(text)
}

// LeakShingle is the run of consecutive words that counts as quoting the
// system prompt.
const LeakShingle = 8

// LeakDetector blocks answers that quote the system prompt (GRD-AC-009).
// The prompt holds no secrets (GRD-REQ-004), but repeating it is the
// signature of a successful extraction attempt, so it is refused.
type LeakDetector struct {
	shingles map[string]bool
	// prefixes holds the first 1..LeakShingle-1 words of every shingle: a
	// quote that ends with one of them may still grow into a shingle.
	prefixes map[string]bool
}

// NewLeakDetector indexes every LeakShingle-word run of the prompt.
func NewLeakDetector(systemPrompt string) *LeakDetector {
	words := normWords(systemPrompt)
	d := &LeakDetector{shingles: map[string]bool{}, prefixes: map[string]bool{}}
	for i := 0; i+LeakShingle <= len(words); i++ {
		d.shingles[strings.Join(words[i:i+LeakShingle], " ")] = true
		for k := 1; k < LeakShingle; k++ {
			d.prefixes[strings.Join(words[i:i+k], " ")] = true
		}
	}
	return d
}

// Hold keeps the start of a possible quote of the prompt from being
// released while it could still grow into a shingle. Without it, a quote
// padded between its words past the window is released piece by piece and
// never seen whole.
func (d *LeakDetector) Hold(text string) int {
	spans := wordSpans(text, LeakShingle-1)
	for k := len(spans); k > 0; k-- {
		run := spans[len(spans)-k:]
		words := make([]string, k)
		for i, s := range run {
			words[i] = s.word
		}
		if d.prefixes[strings.Join(words, " ")] {
			return run[0].start
		}
	}
	return len(text)
}

type wordSpan struct {
	start int
	word  string // lower-cased, as normWords
}

// wordSpans returns the last n words of s with their byte offsets, split
// the same way as normWords.
func wordSpans(s string, n int) []wordSpan {
	var out []wordSpan
	end := len(s)
	for end > 0 && len(out) < n {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		if !isWordRune(r) {
			end -= size
			continue
		}
		start := end
		for start > 0 {
			r, size := utf8.DecodeLastRuneInString(s[:start])
			if !isWordRune(r) {
				break
			}
			start -= size
		}
		out = append(out, wordSpan{start: start, word: strings.ToLower(s[start:end])})
		end = start
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// Name implements Guard.
func (*LeakDetector) Name() string { return StageOutputLeak }

// Check implements Guard.
func (d *LeakDetector) Check(_ context.Context, text string) (Verdict, string, error) {
	words := normWords(text)
	for i := 0; i+LeakShingle <= len(words); i++ {
		if d.shingles[strings.Join(words[i:i+LeakShingle], " ")] {
			return Block, "", nil
		}
	}
	return Allow, text, nil
}

func normWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !isWordRune(r) })
}

// OutputMode selects how much of the answer is held back (design §6).
type OutputMode string

// Output modes.
const (
	// Windowed holds back the last WindowBytes of text. A Block decided
	// after earlier text was released stops the stream with a refusal the
	// client must honour by discarding what it rendered.
	Windowed OutputMode = "windowed"
	// Strict holds back the whole answer until every output stage, the
	// final ones included, has passed: no unguarded byte reaches the client.
	Strict OutputMode = "strict"
)

// DefaultWindowBytes is ≈256 tokens.
const DefaultWindowBytes = 1024

// MinWindowBytes is the smallest window allowed. Matches may be longer:
// an unfinished token is always held back, and stages that match across
// words (the private key header, leak shingles) hold back their own
// unfinished matches (holder).
const MinWindowBytes = 256

// Output runs the streaming output stages over a held-back buffer. Stages
// see only finished tokens, and checked text is released only once it is
// more than the window behind the newest checked byte, so every match is
// complete (and redacted whole) before any of it leaves.
type Output struct {
	stages    []Guard
	mode      OutputMode
	window    int
	pending   string
	released  strings.Builder
	redacted  bool
	unchecked int
}

// NewOutput builds a filter for one answer.
func NewOutput(mode OutputMode, windowBytes int, stages ...Guard) *Output {
	if windowBytes <= 0 {
		windowBytes = DefaultWindowBytes
	}
	windowBytes = max(windowBytes, MinWindowBytes)
	if mode != Strict {
		mode = Windowed
	}
	return &Output{stages: stages, mode: mode, window: windowBytes}
}

// checkEvery is how much new text accumulates between stage runs. Text is
// only ever released right after a run, with the full window still held
// behind it, so batching changes cost, not safety (GRD-NFR-001).
const checkEvery = 128

// Write adds a fragment and returns the text that may be sent now. On a
// Block the stream must stop; nothing more is returned.
func (o *Output) Write(ctx context.Context, fragment string) (string, Decision) {
	o.pending += fragment
	o.unchecked += len(fragment)
	if o.unchecked < checkEvery {
		return "", Decision{Verdict: Allow}
	}
	d, tail := o.check(ctx, false)
	// The window is measured back from the checked text, not the open tail:
	// a long tail must not push out a partial multi-word match before it.
	checked := len(o.pending) - tail
	if d.Blocked() || o.mode == Strict || checked <= o.window {
		return "", d
	}
	cut := checked - o.window
	for _, g := range o.stages {
		if h, ok := g.(holder); ok {
			cut = min(cut, h.Hold(o.pending[:checked]))
		}
	}
	for cut > 0 && !utf8.RuneStart(o.pending[cut]) {
		cut--
	}
	emit := o.pending[:cut]
	o.pending = o.pending[cut:]
	o.released.WriteString(emit)
	return emit, d
}

// check runs the streaming stages over the held-back text. Unless final, the
// open tail (a trailing token that may still grow) is left unchecked and its
// length returned: redacting the start of a half-received secret would let
// the rest of it through as ordinary text.
func (o *Output) check(ctx context.Context, final bool) (Decision, int) {
	o.unchecked = 0
	end := len(o.pending)
	if !final {
		for end > 0 && isTokenByte(o.pending[end-1]) {
			end--
		}
	}
	tail := o.pending[end:]
	d := Evaluate(ctx, o.pending[:end], o.stages...)
	if d.Blocked() {
		o.pending = ""
		return d, 0
	}
	if d.Verdict == Redact {
		o.redacted = true
	}
	o.pending = d.Text + tail
	return d, len(tail)
}

// isTokenByte reports whether c can be part of a secret or email match.
func isTokenByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("._%+-@", c) >= 0
}

// Text is the full cleaned answer so far (released and pending).
func (o *Output) Text() string { return o.released.String() + o.pending }

// Released reports whether any text has already been sent.
func (o *Output) Released() bool { return o.released.Len() > 0 }

// Redacted reports whether any stage redacted text.
func (o *Output) Redacted() bool { return o.redacted }

// Finish runs the final stages over the whole cleaned answer and returns
// the remaining text to send. On a Block nothing is returned; if text was
// already released (windowed mode) the caller must send a refusal.
func (o *Output) Finish(ctx context.Context, final ...Guard) (string, Decision) {
	if d, _ := o.check(ctx, true); d.Blocked() { // the tail written since the last run
		return "", d
	}
	d := Evaluate(ctx, o.Text(), final...)
	if d.Blocked() {
		o.pending = ""
		return "", d
	}
	rest := o.pending
	if d.Verdict == Redact { // a final stage cleaned the text
		o.redacted = true
		full := d.Text
		done := o.released.Len()
		if done <= len(full) && full[:done] == o.released.String() {
			rest = full[done:]
		} else {
			// The cleaned text no longer extends what was sent: refuse rather
			// than send an inconsistent remainder.
			return "", Decision{Verdict: Block, Stage: d.Stage, Reason: "redaction_after_release"}
		}
	}
	o.released.WriteString(rest)
	o.pending = ""
	return rest, d
}
