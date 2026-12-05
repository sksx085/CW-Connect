package core

import "testing"

func TestIsCommandTypo(t *testing.T) {
	tests := []struct {
		input, name string
		want        bool
	}{
		{"swicth_chat", "switch_chat", true},
		{"switch-modle", "switch_model", true},
		{"switchchat", "switch_chat", true},
		{"progresss", "progress", true},
		{"progrxss", "progress", true},
		{"switch-chat", "switch_chat", true},
		{"status", "status", false},
		{"shitch_hcat", "switch_chat", false},
		{"research", "restart", false},
		{"s", "sh", false},
	}
	for _, test := range tests {
		if got := isCommandTypo(test.input, test.name); got != test.want {
			t.Errorf("isCommandTypo(%q, %q) = %v, want %v", test.input, test.name, got, test.want)
		}
	}
}
