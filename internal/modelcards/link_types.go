package modelcards

import "context"

// LinkCandidate is a verified public reference from a model or benchmark catalog.
// Callers validate the chosen candidate again before using it.
type LinkCandidate struct {
	Key       string
	Canonical string
	Release   string
}

// LinkQuestion contains only identifiers from public model metadata.
// Local route IDs, provider hosts, account names, notes and tasks stay local.
type LinkQuestion struct {
	Hint       string
	Current    bool // the provider explicitly labels this family as current
	Candidates []LinkCandidate
}

// LinkChooser returns exactly one zero-based candidate index or -1 per question.
type LinkChooser func(context.Context, []LinkQuestion) ([]int, error)
