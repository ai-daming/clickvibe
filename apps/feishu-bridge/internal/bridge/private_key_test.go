package bridge

import "testing"

func TestPrivateKeyRedaction(t *testing.T) {
	for _, tc := range []struct{ name, raw, safe string }{
		{"JSON", `{"privateKey":"opaque\" payload","private_key_id":"key-7"}`, `{"privateKey":"[REDACTED]","private_key_id":"key-7"}`},
		{"qualified shell assignment", `export SERVICE_PRIVATE_KEY='synthetic value' && verify`, `export SERVICE_PRIVATE_KEY='[REDACTED]' && verify`},
		{"YAML doubled quote", `private-key: 'first''second', status: ready`, `private-key: '[REDACTED]', status: ready`},
		{"adjacent assignments", `api_key= privateKey=synthetic;api_key=synthetic Bearer synthetic done`, `api_key= privateKey=[REDACTED];api_key=[REDACTED] Bearer [REDACTED] done`},
		{"adjacent Bearer", "private_key= Bearer\u00a0synthetic done", "private_key= Bearer\u00a0[REDACTED] done"},
		{"opaque unquoted", `private_key=synthetic== next`, `private_key=[REDACTED] next`},
		{"shell concatenation", `private-key="first"second`, `private-key=[REDACTED]`},
		{"Markdown span", "PRIVATE_KEY=``synthetic ` inline`` then rotate.", "PRIVATE_KEY=``[REDACTED]`` then rotate."},
		{"empty Markdown span", "Use `PRIVATE_KEY=` and `verify`.", "Use `PRIVATE_KEY=` and `verify`."},
		{"truncated quote", `keep private_key="synthetic`, `keep private_key=[REDACTED]`},
		{"CRLF PEM", "start\r\n-----BEGIN RSA PRIVATE KEY-----\r\nsynthetic\r\n-----END RSA PRIVATE KEY----- done", "start\r\n[REDACTED] done"},
		{"escaped encrypted PEM", `start -----BEGIN ENCRYPTED PRIVATE KEY-----\nsynthetic\n-----END ENCRYPTED PRIVATE KEY----- done`, `start [REDACTED] done`},
		{"folded OpenSSH PEM", `start -----BEGIN OPENSSH PRIVATE KEY----- synthetic -----END OPENSSH PRIVATE KEY----- done`, `start [REDACTED] done`},
		{"bare PEM assignment", "private_key:\n-----BEGIN EC PRIVATE KEY-----\nsynthetic\n-----END EC PRIVATE KEY-----\nstatus: ready", "private_key:\n[REDACTED]\nstatus: ready"},
		{"truncated or mismatched PEM", "keep -----BEGIN PRIVATE KEY-----\nsynthetic\n-----END RSA PRIVATE KEY-----\nsynthetic", "keep [REDACTED]"},
		{"YAML literal", "keep private_key: |2-\n  synthetic\n  second", "keep private_key: [REDACTED]"},
		{"YAML folded", "keep private_key: >-\n  synthetic\n  second", "keep private_key: [REDACTED]"},
		{"bare multiline", "keep private_key: synthetic\n  second", "keep private_key: [REDACTED]"},
		{"line continuation", "private_key=synthetic\\\nsecond", "private_key=[REDACTED]"},
		{"ordinary references", "Check private_key_id=key-7 and rotate the private key. -----BEGIN PUBLIC KEY-----", "Check private_key_id=key-7 and rotate the private key. -----BEGIN PUBLIC KEY-----"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactCredentials(tc.raw); got != tc.safe {
				t.Errorf("redacted synthetic fixture = %q, want %q", got, tc.safe)
			}
			if got := RedactCredentials(tc.safe); got != tc.safe {
				t.Errorf("redacting the safe text again = %q, want %q", got, tc.safe)
			}
		})
	}
}
