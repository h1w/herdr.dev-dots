package main

import "strings"

const orchestratorWorktreeInstructions = `- After acceptance save changes, artifacts and findings at the agreed destination. Verify nothing needed remains only in the checkout. Unless the user wants it kept open, close your worker and confirm exit. Only then use git worktree remove without --force for a clean, unused worktree you allocated. Keep the branch and main, shared, external, dirty or needed checkouts. Report pending cleanup.`

const legacyOrchestratorWorktreeInstructions = `- When a delegated task is complete and accepted, preserve the worker's changes, artifacts, and review findings at the agreed destination. Verify that nothing needed exists only in the worker's checkout. Close the worker and confirm it has exited. Then use git worktree remove without --force for a dedicated worktree you allocated if it is clean and no longer needed. Keep the branch and never remove the main checkout, an externally managed worktree, or one still needed for review, another agent, resume, or handoff. If safe removal is not possible, keep the worktree and report why.`

const developerWorktreeInstructions = `Worktree handoff: When the task is complete, preserve your changes and artifacts at the agreed destination, or give the orchestrator the exact branch, commit, and paths it needs to save them. Report verification and any unsaved or untracked work before closing. Do not remove your own worktree. The orchestrator removes a dedicated worktree after you have exited, once the results are saved and the worktree is no longer needed.`

const reviewerWorktreeInstructions = `Worktree handoff: When the review is complete, save findings and any artifacts at the agreed destination, or return them in your final report with the commit and relevant file paths. Flag anything still needed for follow-up before closing. Do not remove your own worktree. The orchestrator removes a dedicated worktree after you have exited, once the findings are saved and the worktree is no longer needed.`

func workerLaunchPrompt(name, profilePrompt string) string {
	var policy string
	switch name {
	case "developer":
		policy = developerWorktreeInstructions
	case "reviewer":
		policy = reviewerWorktreeInstructions
	}
	profilePrompt = strings.TrimSpace(profilePrompt)
	if policy == "" || strings.Contains(profilePrompt, policy) {
		return profilePrompt
	}
	if profilePrompt == "" {
		return policy
	}
	return profilePrompt + "\n\n" + policy
}

const workerBrowserPromptHint = "Browser access: This profile has an isolated persistent Pool browser available via the `herdr-pool-browser` CLI (`herdr-pool-browser help`, `open`, `snapshot`, `click`, `type`, `screenshot`, `close`). Use it when browser interaction is needed."

func appendWorkerBrowserPromptHint(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if strings.Contains(prompt, "herdr-pool-browser") {
		return prompt
	}
	if prompt == "" {
		return workerBrowserPromptHint
	}
	return prompt + "\n\n" + workerBrowserPromptHint
}
