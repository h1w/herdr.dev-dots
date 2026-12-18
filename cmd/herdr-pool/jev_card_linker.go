package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/modelcards"
)

var publicCardID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.:_+/-]{0,199}$`)

// Credentials and priorities are read only when a refresh has questions.
func cardLinker(p Paths) modelcards.LinkChooser {
	return func(ctx context.Context, questions []modelcards.LinkQuestion) ([]int, error) {
		reg, err := loadRegistry(p)
		if err != nil {
			return nil, err
		}
		backend, err := resolveJevRoute(p, reg, true)
		if err != nil {
			return nil, err
		}
		return matchCardLinks(ctx, backend, questions)
	}
}

func matchCardLinks(ctx context.Context, backend JevResolvedBackend, questions []modelcards.LinkQuestion) ([]int, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var results []int
	err := tryJevBackends(ctx, backend, func(ctx context.Context, b JevResolvedBackend) error {
		var err error
		results, err = chooseCardLinks(ctx, b, questions)
		return err
	})
	return results, err
}

// chooseCardLinks resolves model identity links for one already-resolved JEV
// backend. It performs no registry loading or provider selection.
func chooseCardLinks(ctx context.Context, backend JevResolvedBackend, questions []modelcards.LinkQuestion) ([]int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(questions) == 0 {
		return []int{}, nil
	}

	for _, q := range questions {
		if !validCardPublicID(q.Hint) {
			return nil, errors.New("invalid JEV card question")
		}
		if len(q.Candidates) < 1 || len(q.Candidates) > 6 {
			return nil, errors.New("invalid JEV card question")
		}
		for _, c := range q.Candidates {
			if !validCardPublicID(c.Key) || !validCardPublicID(c.Canonical) {
				return nil, errors.New("invalid JEV card candidate")
			}
			if !validCardRelease(c.Release) {
				return nil, errors.New("invalid JEV card candidate")
			}
		}
	}

	results := make([]int, 0, len(questions))
	for start := 0; start < len(questions); start += 12 {
		end := start + 12
		if end > len(questions) {
			end = len(questions)
		}
		batch := questions[start:end]
		got, err := runCardLinkBatch(ctx, backend, batch)
		if err != nil {
			return nil, err
		}
		results = append(results, got...)
	}
	return results, nil
}

func cardLinkRequest(model string, questions []modelcards.LinkQuestion) JevSystemOneRequest {
	qs := map[string]JevSystemOneQuestion{}
	var state strings.Builder
	state.WriteString("Match each target to a public catalog record by exact maker and model ID. A provider product can have a different canonical name. Keep every version number.\n")
	for i, q := range questions {
		key := fmt.Sprintf("q%d", i)
		if q.Current && len(q.Candidates) > 0 {
			fmt.Fprintf(&state, "%s target: %s (latest). Manufacturer's current release: %s. The catalog appends MMDD to the family ID.\n", key, q.Hint, q.Candidates[0].Release)
		} else {
			fmt.Fprintf(&state, "%s target: %s\n", key, q.Hint)
		}
		criteria := map[string]string{}
		for j, c := range q.Candidates {
			if strings.HasPrefix(c.Key, "benchlm/") || strings.HasPrefix(c.Key, "aa/") {
				criteria[strconv.Itoa(j)] = fmt.Sprintf("Public model %s verified by the catalog name or release reference, release %s, benchmark lookup key %s", c.Canonical, c.Release, c.Key)
				continue
			}
			maker, _, _ := strings.Cut(c.Canonical, "/")
			leaf := c.Key[strings.LastIndexByte(c.Key, '/')+1:]
			criteria[strconv.Itoa(j)] = fmt.Sprintf("Public model %s/%s, canonical ID %s, release %s, catalog %s", maker, leaf, c.Canonical, c.Release, c.Key)
		}
		instruction := "Which record matches " + key + "? Match the public model ID or canonical ID. Ignore a free tier suffix. Choose none if unsure."
		criteria["none"] = "Neither the public model ID nor the canonical ID matches the target, or the release is ambiguous."
		if q.Current {
			instruction = "Which record is the current release of " + key + "? Match the maker and family exactly. Verify the trailing MMDD against the manufacturer's release date."
			criteria["none"] = "Different maker, family, or release date, or no unique current release."
		}
		qs[key] = JevSystemOneQuestion{
			Type:         "choice",
			Instructions: instruction,
			Criteria:     criteria,
		}
	}

	return JevSystemOneRequest{Model: model, State: state.String(), Questions: qs}
}

func runCardLinkBatch(ctx context.Context, backend JevResolvedBackend, questions []modelcards.LinkQuestion) ([]int, error) {
	request := cardLinkRequest(backend.Model, questions)
	resp, err := callJevSystemOne(ctx, backend, request)
	if err != nil {
		return nil, errors.New("JEV card linker request failed")
	}
	if resp.Answers == nil {
		return nil, errors.New("JEV card linker invalid response")
	}

	out := make([]int, 0, len(questions))
	for i := range questions {
		key := fmt.Sprintf("q%d", i)
		ans, ok := resp.Answers[key]
		if !ok {
			return nil, errors.New("JEV card linker missing answer")
		}
		if strings.TrimSpace(ans.Type) != "choice" {
			return nil, errors.New("JEV card linker invalid answer type")
		}

		index, err := cardLinkAnswer(ans, request.Questions[key].Criteria)
		if err != nil {
			return nil, err
		}
		out = append(out, index)
	}
	return out, nil
}

// A well-formed abstention is a successful decision. An unknown ID, a
// contradictory answer or a tie is an invalid response and permits fallback.
func cardLinkAnswer(ans JevSystemOneAnswer, allowed map[string]string) (int, error) {
	invalid := errors.New("JEV card linker invalid choice")
	choice := strings.TrimSpace(ans.Choice)
	best, score, tied := "", -1.0, false
	if math.IsNaN(ans.Confidence) || ans.Confidence < 0 || ans.Confidence > 1 {
		return -1, invalid
	}
	for key, p := range ans.Probabilities {
		if allowed[key] == "" || math.IsNaN(p) || p < 0 || p > 1 {
			return -1, invalid
		}
		if p > score {
			best, score, tied = key, p, false
		} else if p == score {
			tied = true
		}
	}
	if choice == "" {
		choice = best
	}
	if allowed[choice] == "" || tied || best != "" && best != choice {
		return -1, invalid
	}
	// System One's confidence can be the gap between the two best
	// probabilities, e.g. .71 versus .29 yields confidence .42.
	// Assess the winning probability directly when supplied.
	if choice == "none" || best != "" && score < 0.7 || best == "" && ans.Confidence < 0.5 {
		return -1, nil
	}
	return strconv.Atoi(choice)
}

func validCardPublicID(s string) bool {
	if s == "" || s != strings.TrimSpace(s) {
		return false
	}
	if strings.ContainsAny(s, " \t\n\r") || strings.Contains(s, "..") || strings.Contains(s, "://") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if strings.HasPrefix(strings.ToLower(part), "custom-") {
			return false
		}
	}
	return publicCardID.MatchString(s)
}

func validCardRelease(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}
