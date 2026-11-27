package scan

import (
	"crypto/sha256"
	"strings"
	"testing"
)

// fake builds a deterministic high-entropy string from an alphabet, so no
// credential-shaped literal appears in this file (the gitleaks pre-commit
// hook scans it too).
func fake(seed, alphabet string, n int) string {
	var sb strings.Builder
	sum := sha256.Sum256([]byte(seed))
	for i := 0; sb.Len() < n; i++ {
		if i == len(sum) {
			sum = sha256.Sum256(sum[:])
			i = 0
		}
		sb.WriteByte(alphabet[int(sum[i])%len(alphabet)])
	}
	return sb.String()
}

const (
	upper32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	b64     = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	b64url  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
)

func TestRedact(t *testing.T) {
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	keyID := "AKIA" + fake("id", upper32, 16)
	secret := fake("secret", b64, 40)
	session := fake("session", b64, 300)
	access := fake("access", b64url, 80)
	eks := "k8s-aws-v1." + fake("eks", b64url, 200)
	cases := []struct {
		name, text, secret, rule string
	}{
		{"credentials file", "[x]\naws_access_key_id = " + keyID + "\n", keyID, ""},
		{"secret key", "aws_secret_access_key = " + secret + "\n", secret, "aws-secret-access-key"},
		{
			"sts json",
			`{"Credentials": {"SecretAccessKey": "` + secret + `", "SessionToken": "` + session + `"}}`,
			session,
			"aws-session-token",
		},
		{
			"sso cache",
			`{"startUrl": "https://x.awsapps.com/start", "accessToken": "` + access + `"}`,
			access,
			"aws-sso-cache-token",
		},
		{"eks token", `{"status": {"token": "` + eks + `"}}`, eks, "eks-token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, counts := s.Redact(tc.text)
			if strings.Contains(out, tc.secret) {
				t.Fatalf("secret survived: %q", out)
			}
			if !strings.Contains(out, "[REDACTED:") || len(counts) == 0 {
				t.Fatalf("no redaction marker: %q %v", out, counts)
			}
			if tc.rule != "" && counts[tc.rule] == 0 {
				t.Errorf("counts = %v, want rule %s", counts, tc.rule)
			}
		})
	}
}

func TestRedactLeavesPlainOutput(t *testing.T) {
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	text := "NAME                    READY   STATUS    RESTARTS   AGE\nweb-0                   1/1     Running   0          3d\n"
	out, counts := s.Redact(text)
	if out != text || counts != nil {
		t.Fatalf("changed plain output: %q %v", out, counts)
	}
}
