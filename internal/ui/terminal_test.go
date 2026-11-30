package ui

import (
	"reflect"
	"strings"
	"testing"
)

func TestDisplayWidth(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int
	}{
		{"ascii", "zoorik", 6},
		{"color codes take no room", green + "ok" + reset, 2},
		{"east asian wide", "日本", 4},
		{"emoji", "🚀 go", 5},
		{"combining mark", "é", 1},
		{"empty", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := displayWidth(tt.in); got != tt.want {
				t.Errorf("displayWidth(%q) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestTruncateToWidth(t *testing.T) {
	tests := []struct {
		in    string
		limit int
		want  string
	}{
		{"short", 10, "short"},
		{"exactly ten", 11, "exactly ten"},
		{"Installing the Zoorik agent", 12, "Installin..."},
		{"日本語の文字", 7, "日本..."},
		{"anything", 1, "anything"},
	}
	for _, tt := range tests {
		got := truncateToWidth(tt.in, "...", tt.limit)
		if got != tt.want {
			t.Errorf("truncateToWidth(%q, %d) = %q, want %q", tt.in, tt.limit, got, tt.want)
		}
		if tt.limit > 1 && displayWidth(got) > tt.limit {
			t.Errorf("truncateToWidth(%q, %d) is %d wide", tt.in, tt.limit, displayWidth(got))
		}
	}
}

func TestWrap(t *testing.T) {
	t.Run("lines stay within the limit", func(t *testing.T) {
		text := strings.Repeat("word ", 30)
		for _, line := range wrap(text, 24) {
			if displayWidth(line) > 24 {
				t.Errorf("line %q is wider than 24", line)
			}
		}
	})
	t.Run("a bullet gets a hanging indent", func(t *testing.T) {
		got := wrap("  · first second third fourth fifth", 20)
		want := []string{"  · first second", "    third fourth", "    fifth"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("wrap() = %q, want %q", got, want)
		}
	})
	t.Run("newlines and blank lines are kept", func(t *testing.T) {
		got := wrap("one\n\ntwo", 40)
		if want := []string{"one", "", "two"}; !reflect.DeepEqual(got, want) {
			t.Errorf("wrap() = %q, want %q", got, want)
		}
	})
	t.Run("a tiny limit is raised to 20", func(t *testing.T) {
		got := wrap("alpha beta gamma delta", 5)
		if want := []string{"alpha beta gamma", "delta"}; !reflect.DeepEqual(got, want) {
			t.Errorf("wrap() = %q, want %q", got, want)
		}
	})
}
