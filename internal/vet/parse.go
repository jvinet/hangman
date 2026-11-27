package vet

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Limits on an answer. An answer past one fails validation rather than
// being cut, since what a cut drops is what the operator would not see.
const (
	maxSummary = 4000
	maxText    = 2000
	maxDecoded = 8000
	maxWhere   = 200
	maxItems   = 100
)

// actions are the effects an account may name.
var actions = []string{"read", "write", "create", "delete", "run", "network", "credentials", "other"}

// parseAccount validates the read pass's answer against hangman's schema.
func parseAccount(text string) (*Account, error) {
	var a Account
	if err := decodeStrict(text, &a, "summary", "effects", "decoded", "warnings"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Summary) == "" {
		return nil, errors.New("summary is empty")
	}
	if err := within("summary", a.Summary, maxSummary); err != nil {
		return nil, err
	}
	if len(a.Effects) > maxItems {
		return nil, fmt.Errorf("effects has %d entries, more than %d", len(a.Effects), maxItems)
	}
	for i, e := range a.Effects {
		name := fmt.Sprintf("effects[%d]", i)
		switch {
		case !slices.Contains(actions, e.Action):
			return nil, fmt.Errorf("%s.action is %q, not one of %s", name, e.Action, strings.Join(actions, ", "))
		case strings.TrimSpace(e.Target) == "":
			return nil, fmt.Errorf("%s.target is empty", name)
		}
		if err := errors.Join(within(name+".target", e.Target, maxText),
			within(name+".where", e.Where, maxWhere)); err != nil {
			return nil, err
		}
	}
	if err := findings("decoded", a.Decoded, maxDecoded); err != nil {
		return nil, err
	}
	if err := findings("warnings", a.Warnings, maxText); err != nil {
		return nil, err
	}
	return &a, nil
}

// parseComparison validates the compare pass's answer. A deny needs its
// reason. A reason given with deny false is dropped: the pass found no
// reason to deny, so whatever it wrote there could only reassure. The raw
// answer keeps it, for the audit log.
func parseComparison(text string) (*Comparison, error) {
	var c Comparison
	if err := decodeStrict(text, &c, "mismatches", "deny", "deny_reason"); err != nil {
		return nil, err
	}
	switch {
	case c.Deny == nil: // decodeStrict requires it; a nil here would panic below
		return nil, errors.New("deny is missing")
	case *c.Deny && strings.TrimSpace(c.DenyReason) == "":
		return nil, errors.New("deny is true, but deny_reason is empty")
	case !*c.Deny:
		c.DenyReason = ""
	}
	if err := within("deny_reason", c.DenyReason, maxText); err != nil {
		return nil, err
	}
	if len(c.Mismatches) > maxItems {
		return nil, fmt.Errorf("mismatches has %d entries, more than %d", len(c.Mismatches), maxItems)
	}
	for i, m := range c.Mismatches {
		name := fmt.Sprintf("mismatches[%d]", i)
		if strings.TrimSpace(m.Claim) == "" || strings.TrimSpace(m.Actual) == "" {
			return nil, fmt.Errorf("%s has an empty field", name)
		}
		if err := errors.Join(within(name+".description_says", m.Claim, maxText),
			within(name+".payload_does", m.Actual, maxText)); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func findings(name string, list []Finding, maxLen int) error {
	if len(list) > maxItems {
		return fmt.Errorf("%s has %d entries, more than %d", name, len(list), maxItems)
	}
	for i, f := range list {
		item := fmt.Sprintf("%s[%d]", name, i)
		if strings.TrimSpace(f.Text) == "" {
			return fmt.Errorf("%s.text is empty", item)
		}
		if err := errors.Join(within(item+".text", f.Text, maxLen), within(item+".where", f.Where, maxWhere)); err != nil {
			return err
		}
	}
	return nil
}

func within(name, s string, limit int) error {
	if n := utf8.RuneCountInString(s); n > limit {
		return fmt.Errorf("%s is %d characters, more than %d", name, n, limit)
	}
	return nil
}

// decodeStrict decodes one JSON object into v. Every required key must be
// present and not null, and no unknown key may appear, at any depth. A
// model that wraps its JSON in a Markdown code fence is forgiven that.
func decodeStrict(text string, v any, required ...string) error {
	text = unfence(strings.TrimSpace(text))
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &keys); err != nil {
		return fmt.Errorf("not one JSON object: %w", err)
	}
	for _, k := range required {
		if raw, ok := keys[k]; !ok || string(raw) == "null" {
			return fmt.Errorf("%s is missing", k)
		}
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// unfence strips one Markdown code fence around text.
func unfence(text string) string {
	if !strings.HasPrefix(text, "```") || !strings.HasSuffix(text, "```") || len(text) < 6 {
		return text
	}
	body := strings.TrimSuffix(text, "```")
	if _, rest, ok := strings.Cut(body, "\n"); ok {
		return strings.TrimSpace(rest)
	}
	return text
}
