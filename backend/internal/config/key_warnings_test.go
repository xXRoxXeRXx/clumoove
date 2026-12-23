package config

import (
	"strings"
	"testing"
)

func TestKeyWarnings(t *testing.T) {
	strong := strings.Repeat("k", 32)
	tests := []struct {
		name, encryption, jwt string
		want                  int
	}{
		{"strong", strong, strong + "j", 0},
		{"worker without JWT key", strong, "", 0},
		{"short encryption key", "short", strong, 1},
		{"published CasaOS keys", "enc_casaos_clumoove_encryption_key_v1_32b", "jwt_casaos_clumoove_jwt_signing_key_32bytes_v1", 2},
		{"published TrueNAS keys", "clumoove_32_byte_aes_encryption_key_default", "clumoove_32_byte_jwt_signing_key_default", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := KeyWarnings(tt.encryption, tt.jwt); len(got) != tt.want {
				t.Fatalf("KeyWarnings() = %v, want %d warnings", got, tt.want)
			}
		})
	}
}

func TestParseTrustedProxyHops(t *testing.T) {
	for raw, want := range map[string]int{"": 0, "0": 0, "false": 0, "yes": 0, "-1": 0, "99": 0, "1": 1, "true": 1, "TRUE": 1, "2": 2} {
		if got := parseTrustedProxyHops(raw); got != want {
			t.Errorf("parseTrustedProxyHops(%q) = %d, want %d", raw, got, want)
		}
	}
}
