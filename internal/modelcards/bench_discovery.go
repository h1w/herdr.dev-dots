package modelcards

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const benchModelsSearchPath = "/v1/models"

type benchDiscoveryPage struct {
	Pagination *benchDiscoveryPagination `json:"pagination"`
	Items      *[]benchDiscoveryItem     `json:"items"`
}
type benchDiscoveryPagination struct {
	Offset     *int `json:"offset"`
	Limit      *int `json:"limit"`
	Total      *int `json:"total"`
	NextOffset *int `json:"nextOffset"`
}
type benchDiscoveryItem struct {
	CanonicalModelKey string                 `json:"canonicalModelKey"`
	Slug              string                 `json:"slug"`
	Creator           string                 `json:"creator"`
	Name              string                 `json:"name"`
	ReleaseDate       string                 `json:"releaseDate"`
	Sources           []benchDiscoverySource `json:"sources"`
}
type benchDiscoverySource struct {
	URL  string `json:"url"`
	Kind string `json:"kind"`
}

var (
	benchSafeSlug  = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	benchSizeToken = regexp.MustCompile(`^a?[0-9]+[bm]$`)
)

// benchCandidates searches the public catalog once for a verified BenchLM key.
func benchCandidates(ctx context.Context, get Fetch, t Target) ([]LinkCandidate, error) {
	if get == nil {
		return nil, fmt.Errorf("benchlm discovery: nil Fetch")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ns, model := canonicalParts(t.Canonical)
	if ns == "" || model == "" || !validModelsTarget(t.Canonical) || t.Release == "" || isLatestAlias(model) {
		return nil, nil
	}
	q := benchSearchQuery(model, t.Release)
	if q == "" {
		return nil, nil
	}
	path := benchModelsSearchPath + "?" + url.Values{"query": []string{q}, "limit": []string{"25"}}.Encode()
	var page benchDiscoveryPage
	if err := get(ctx, path, &page); err != nil {
		return nil, fmt.Errorf("benchlm discovery: %w", err)
	}
	if page.Items == nil || page.Pagination == nil || page.Pagination.Offset == nil || page.Pagination.Limit == nil || page.Pagination.Total == nil || *page.Pagination.Offset != 0 || *page.Pagination.Limit != 25 || *page.Pagination.Total != len(*page.Items) || page.Pagination.NextOffset != nil {
		return nil, nil
	}
	key := normalizeID(model)
	var match *benchDiscoveryItem
	var reference *benchDiscoveryItem
	var referenceAmbiguous bool
	var mismatch string
	for i := range *page.Items {
		item := &(*page.Items)[i]
		if !creatorMatchesTarget(ns, item.Creator) {
			continue
		}
		sameName := normalizeID(item.Name) == key
		proof := hasBenchReleaseEvidence(item.Sources, ns, model)
		sameID := normalizeID(item.CanonicalModelKey) == key
		if !sameName && !proof && !sameID {
			continue
		}
		check := compareRelease(t.Release, item.ReleaseDate)
		if check == releaseDiffers {
			if sameName || sameID {
				mismatch = normalizeRelease(item.ReleaseDate)
			}
			if sameName && !sameID {
				if reference != nil {
					referenceAmbiguous = true
				} else {
					reference = item
				}
			}
			continue
		}
		if check != releaseEqual {
			continue
		}
		if sameID {
			if t.diagnostic != nil && t.diagnostic.Reason == "not_listed" {
				t.diagnostic.Reason = "no_scores"
			}
			return nil, nil
		}
		if match != nil {
			return nil, nil
		}
		match = item
	}
	if match == nil && reference != nil {
		if _, _, dated := datedCanonical(t.Canonical, t.Release); dated {
			return nil, nil
		}
		if referenceAmbiguous {
			return nil, nil
		}
		release := normalizeRelease(reference.ReleaseDate)
		if t.diagnostic != nil {
			t.diagnostic.SourceRelease = release
			t.diagnostic.Reason = "release_mismatch"
		}
		// Return a candidate carrying the BenchLM release. The caller must put
		// it through explicit JEV approval and fetch it under an isolated key.
		slug := strings.ToLower(strings.TrimSpace(reference.CanonicalModelKey))
		if !benchSafeSlug.MatchString(slug) || slug == normalizeID(model) {
			return nil, nil
		}
		return []LinkCandidate{{Key: "benchlm/" + slug, Canonical: ns + "/" + normalizeID(model), Release: release}}, nil
	}
	if match == nil && mismatch != "" && t.diagnostic != nil {
		t.diagnostic.SourceRelease = mismatch
		t.diagnostic.Reason = "release_mismatch"
		return nil, nil
	}
	if match == nil {
		return nil, nil
	}
	slug := strings.ToLower(strings.TrimSpace(match.CanonicalModelKey))
	if !benchSafeSlug.MatchString(slug) {
		return nil, nil
	}
	canonical := ns + "/" + normalizeID(model)
	return []LinkCandidate{{Key: "benchlm/" + slug, Canonical: canonical, Release: t.Release}}, nil
}

func benchSearchQuery(model, release string) string {
	words := strings.Fields(strings.NewReplacer("-", " ", "_", " ").Replace(model))
	if len(words) == 0 {
		return ""
	}
	last := words[len(words)-1]
	date, _ := releaseDate(release)
	mmdd := ""
	if len(date) == 10 {
		mmdd = date[5:7] + date[8:10]
	}
	if last == mmdd && mmdd != "" {
		words = words[:len(words)-1]
	}
	for len(words) > 1 {
		w := words[len(words)-1]
		if benchSizeToken.MatchString(w) {
			words = words[:len(words)-1]
			continue
		}
		break
	}
	return strings.Join(words, " ")
}

func hasBenchReleaseEvidence(sources []benchDiscoverySource, namespace, model string) bool {
	if len(sources) == 0 {
		return false
	}
	for _, source := range sources {
		if source.Kind != "release-reference" {
			continue
		}
		u, err := url.Parse(source.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() != "huggingface.co" || u.Port() != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) != 2 {
			continue
		}
		owner, product := normalizeID(parts[0]), normalizeID(parts[1])
		ns := normalizeID(namespace)
		target := normalizeID(model)
		if strings.HasPrefix(product, ns+"-") {
			product = strings.TrimPrefix(product, ns+"-")
		}
		product = strings.TrimSuffix(product, "-bf16")
		if owner == ns && product == target {
			return true
		}
	}
	return false
}
