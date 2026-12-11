package main

import "testing"

func TestWorkerWorktreePromptsPreserveProfileText(t *testing.T) {
	for _, tt := range []struct{ role, policy string }{
		{"developer", developerWorktreeInstructions},
		{"reviewer", reviewerWorktreeInstructions},
	} {
		t.Run(tt.role, func(t *testing.T) {
			if got := workerLaunchPrompt(tt.role, ""); got != tt.policy {
				t.Errorf("empty profile prompt: got %q, want %q", got, tt.policy)
			}
			want := "Custom instructions.\n\n" + tt.policy
			if got := workerLaunchPrompt(tt.role, "Custom instructions."); got != want {
				t.Errorf("custom profile prompt: got %q, want %q", got, want)
			}
			if got := workerLaunchPrompt(tt.role, want); got != want {
				t.Errorf("stored policy was duplicated: %q", got)
			}
		})
	}
	if got := workerLaunchPrompt("3d-model-creator", "Custom profile"); got != "Custom profile" {
		t.Errorf("unrelated role changed: %q", got)
	}
}
