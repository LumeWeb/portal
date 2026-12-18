package core

import "testing"

func TestIsAnonEmail(t *testing.T) {
	tests := []struct {
		name  string
		email string
		want  bool
	}{
		{"canonical anon email", "anon_0xabc123@local.invalid", true},
		{"uppercase domain", "anon_0xabc123@LOCAL.INVALID", true},
		{"uppercase prefix", "ANON_0xabc123@local.invalid", true},
		{"surrounding whitespace", "  anon_0xabc123@local.invalid  ", true},
		{"normal email", "user@example.com", false},
		{"anon prefix on real domain", "anon_user@example.com", false},
		{"reserved domain without anon prefix", "user@local.invalid", false},
		{"reserved domain suffix attack", "anon_0xabc@evil.local.invalid", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAnonEmail(tt.email); got != tt.want {
				t.Errorf("IsAnonEmail(%q) = %v, want %v", tt.email, got, tt.want)
			}
		})
	}
}