package text

import "testing"

func TestOneLine(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"already one line", "a b c", "a b c"},
		{"newlines and tabs", "first\n\tsecond\r\nthird", "first second third"},
		{"surrounding and repeated space", "  a   b  ", "a b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := OneLine(tt.in); got != tt.want {
				t.Errorf("OneLine(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestOrText(t *testing.T) {
	tests := []struct {
		name, value, fallback, want string
	}{
		{"value kept", "x", "fallback", "x"},
		{"value kept untrimmed", " x ", "fallback", " x "},
		{"empty uses fallback", "", "fallback", "fallback"},
		{"blank uses fallback", " \t\n", "fallback", "fallback"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := OrText(tt.value, tt.fallback); got != tt.want {
				t.Errorf("OrText(%q, %q) = %q, want %q", tt.value, tt.fallback, got, tt.want)
			}
		})
	}
}

func TestOrNone(t *testing.T) {
	if got := OrNone(""); got != "none" {
		t.Errorf(`OrNone("") = %q, want "none"`, got)
	}
	if got := OrNone("ctx"); got != "ctx" {
		t.Errorf(`OrNone("ctx") = %q, want "ctx"`, got)
	}
}
