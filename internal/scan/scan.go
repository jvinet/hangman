// Package scan finds credentials in command output before it goes back to
// vm-dev, and replaces each match with [REDACTED:<rule>]. It uses gitleaks'
// rule set plus rules for what vm-ops holds. It is a speed bump, not a
// boundary: a command that gets past review can encode its output.
package scan

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rs/zerolog"
	"github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/logging"
)

// Scanner redacts credentials. It is safe for concurrent use.
type Scanner struct {
	detector *detect.Detector
}

// extraRules cover the credentials vm-ops itself holds.
var extraRules = []config.Rule{
	{
		RuleID:      "aws-secret-access-key",
		Description: "AWS secret access key",
		Regex: regexp.MustCompile(`(?i)(?:aws_?secret_?access_?key|secretaccesskey)["']?\s*[:=]\s*["']?` +
			`([A-Za-z0-9/+=]{40})(?:[^A-Za-z0-9/+=]|$)`),
		SecretGroup: 1,
		Keywords:    []string{"secret"},
	},
	{
		RuleID:      "aws-session-token",
		Description: "AWS session token",
		Regex: regexp.MustCompile(`(?i)(?:aws_?session_?token|sessiontoken)["']?\s*[:=]\s*["']?` +
			`([A-Za-z0-9/+=]{100,})`),
		SecretGroup: 1,
		Keywords:    []string{"session"},
	},
	{
		RuleID:      "aws-sso-cache-token",
		Description: "AWS SSO token cache field",
		Regex:       regexp.MustCompile(`(?i)"(?:accessToken|refreshToken|clientSecret)"\s*:\s*"([^"]{20,})"`),
		SecretGroup: 1,
		Keywords:    []string{"accesstoken", "refreshtoken", "clientsecret"},
	},
	{
		RuleID:      "eks-token",
		Description: "EKS bearer token",
		Regex:       regexp.MustCompile(`k8s-aws-v1\.[A-Za-z0-9_-]{20,}`),
		Keywords:    []string{"k8s-aws-v1"},
	},
}

// New builds a scanner from gitleaks' default rules plus hangman's own.
func New() (*Scanner, error) {
	// gitleaks logs to stderr, which would draw over the TUI.
	logging.Logger = zerolog.Nop()
	base, err := detect.NewDetectorDefaultConfig()
	if err != nil {
		return nil, fmt.Errorf("loading gitleaks rules: %w", err)
	}
	cfg := base.Config
	for _, r := range extraRules {
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("rule %s: %w", r.RuleID, err)
		}
		cfg.Rules[r.RuleID] = r
		cfg.OrderedRules = append(cfg.OrderedRules, r.RuleID)
		for _, k := range r.Keywords {
			cfg.Keywords[strings.ToLower(k)] = struct{}{}
		}
	}
	return &Scanner{detector: detect.NewDetector(cfg)}, nil
}

// Redact replaces every credential in text, and counts replacements per rule.
func (s *Scanner) Redact(text string) (string, map[string]int) {
	findings := s.detector.DetectString(text)
	if len(findings) == 0 {
		return text, nil
	}
	rules := map[string]string{} // secret -> rule
	for _, f := range findings {
		secret := f.Secret
		if secret == "" {
			secret = f.Match
		}
		if len(secret) < 8 {
			continue
		}
		if _, seen := rules[secret]; !seen {
			rules[secret] = f.RuleID
		}
	}
	secrets := make([]string, 0, len(rules))
	for sec := range rules {
		secrets = append(secrets, sec)
	}
	// Longest first, so a secret that contains another is replaced whole.
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	counts := map[string]int{}
	for _, sec := range secrets {
		n := strings.Count(text, sec)
		if n == 0 {
			continue
		}
		rule := rules[sec]
		text = strings.ReplaceAll(text, sec, "[REDACTED:"+rule+"]")
		counts[rule] += n
	}
	return text, counts
}
