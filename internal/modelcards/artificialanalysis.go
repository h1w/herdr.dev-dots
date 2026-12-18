package modelcards

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	aaFreeModelsPath = "/api/v2/language/models/free"
	aaMaxPages       = 100
	aaMaxRows        = 20000
	aaDefaultEffort  = "default"
	aaAttribution    = "Artificial Analysis"
)

// ArtificialAnalysis reads the Free language-model list from Artificial
// Analysis and records only Intelligence Index v5 values.
//
// The list is paginated and is read to the end so that an absent target is a
// verified miss, not an unfinished page. A source row matches on its slug, on
// a creator compatible with the target's namespace, and on an effort parsed
// from the model name: a level listed in Target.Levels matches only that
// level, a target without levels matches only the row with no effort suffix
// (stored under "default"), and a "max" row is never reused for another level.
// A target that carries a release date only matches a row with that exact
// date. The response's intelligence_index_version must be v5 (major version 5)
// before any value is recorded; otherwise no AA value is transferred.
//
// frontiercode_v2_0 is present in the Free payload only as a model-level
// evaluation, without a harness or effort binding, so Ratings.FC2 stays
// unknown. Row-level defects are skipped; malformed page envelopes and
// inconsistent pagination return an error.
func ArtificialAnalysis(ctx context.Context, get Fetch, targets []Target) (map[string]Ratings, error) {
	return artificialAnalysis(ctx, get, targets, nil)
}

func artificialAnalysis(ctx context.Context, get Fetch, targets []Target, choose LinkChooser) (map[string]Ratings, error) {
	if get == nil {
		return nil, errors.New("artificial analysis: nil Fetch")
	}
	unique, err := uniqueTargets(targets)
	if err != nil {
		return nil, fmt.Errorf("artificial analysis: %w", err)
	}
	results := make(map[string]Ratings)
	if len(unique) == 0 {
		return results, nil
	}
	usable := make([]Target, 0, len(unique))
	for _, target := range unique {
		slug := target.sourceKey()
		if slug == "" || isLatestAlias(slug) {
			setDiagnostic(target.diagnostic, "rolling_id", "", nil)
			continue
		}
		usable = append(usable, target)
	}
	if len(usable) == 0 {
		return results, nil
	}

	rows, malformed, version, err := fetchAAModels(ctx, get)
	if err != nil {
		return nil, err
	}
	if math.Trunc(version) != 5 {
		return results, nil
	}

	bySlug := make(map[string][]aaRow)
	byExactSlug := make(map[string][]aaRow)
	for _, row := range rows {
		bySlug[row.normSlug] = append(bySlug[row.normSlug], row)
		if row.rawSlug != row.normSlug {
			byExactSlug[row.rawSlug] = append(byExactSlug[row.rawSlug], row)
		}
	}

	if choose != nil {
		matchAALinks(ctx, choose, usable, bySlug)
		// uniqueTargets made a validated copy. Persist only the accepted IDs.
		lookups := map[string]string{}
		for _, t := range usable {
			lookups[t.resultKey()] = t.lookup
		}
		for i, t := range targets {
			targets[i].lookup = lookups[t.resultKey()]
		}
	}
	var matchErr error
	for _, target := range usable {
		namespace, _ := canonicalParts(target.Canonical)
		slug := target.sourceKey()
		candidates := bySlug[slug]
		if target.lookup != "" && len(byExactSlug[slug]) > 0 {
			// An approved lookup can use AA's exact per-effort slug. Retain the
			// creator, release and requested effort checks below.
			candidates = append(candidates[:len(candidates):len(candidates)], byExactSlug[slug]...)
		}
		if reason, ok := malformed[slug]; ok && len(candidates) == 0 {
			if matchErr == nil {
				matchErr = fmt.Errorf("artificial analysis: model %q: malformed source row: %s", target.Canonical, reason)
			}
			continue
		}
		// Keep reference scores in diagnostics, where they cannot be mistaken
		// for scores belonging to the target release or its active efforts.
		if target.diagnostic != nil {
			target.diagnostic.Published = aaPublished(rows, target, namespace)
			if len(target.diagnostic.Published) > 0 {
				target.diagnostic.method, target.diagnostic.attribution = aaMethod(version), aaAttribution
			}
		}
		levels, err := aaTargetLevels(target)
		if err != nil {
			if matchErr == nil {
				matchErr = fmt.Errorf("artificial analysis: %w", err)
			}
			continue
		}
		values := make(map[string]float64)
		for _, level := range levels {
			value, ok, err := aaMatch(candidates, target, namespace, level)
			if err != nil {
				if matchErr == nil {
					matchErr = fmt.Errorf("artificial analysis: target %q effort %q: %w", target.Canonical, level.label, err)
				}
				continue
			}
			if ok {
				values[level.label] = value
			}
		}
		available := make([]string, 0, len(candidates))
		dateSet := make(map[string]struct{})
		for _, row := range candidates {
			if row.intelligence == nil || !creatorMatchesTarget(namespace, row.creator) {
				continue
			}
			date := normalizeRelease(row.release)
			if date == "" || validReleaseDate(date) != nil {
				continue
			}
			if date == normalizeRelease(target.Release) {
				if row.effort != "" {
					available = append(available, row.effort)
				}
			} else {
				dateSet[date] = struct{}{}
			}
		}
		if len(values) == 0 {
			switch {
			case len(available) > 0:
				setDiagnostic(target.diagnostic, "no_matching_effort", normalizeRelease(target.Release), available)
			case target.Release != "" && len(dateSet) == 1:
				for date := range dateSet {
					setDiagnostic(target.diagnostic, "release_mismatch", date, nil)
				}
			case len(candidates) == 0:
				setDiagnostic(target.diagnostic, "not_listed", "", nil)
			}
			continue
		}
		setDiagnostic(target.diagnostic, "", normalizeRelease(target.Release), available)
		results[target.resultKey()] = Ratings{
			AA:          values,
			Method:      aaMethod(version),
			Attribution: aaAttribution,
		}
	}
	return results, matchErr
}

// A public name can omit an MoE parameter count (for example 501B-A23B).
// Preserve all version numbers and variant labels. Short names may only be
// shown with an exact slug and date, or a separately verified BenchLM record
// with the very same key and date. Never use this for aaMatch or routing.
var parameterCounts = regexp.MustCompile(`-[1-9][0-9]*b-a[1-9][0-9]*b$`)

func (t Target) publishedNameMatches(row aaRow, name, short string) bool {
	if row.name == name {
		return true
	}
	if short == name || short != row.name || row.rawSlug == "" {
		return false
	}
	if row.rawSlug == short && compareRelease(t.Release, row.release) == releaseEqual {
		return true
	}
	for _, proof := range t.benchReferences {
		if len(proof.Base) > 0 && proof.Key == row.rawSlug && compareRelease(proof.Release, row.release) == releaseEqual {
			return true
		}
	}
	return false
}

func aaPublished(rows []aaRow, target Target, namespace string) []PublishedScore {
	_, targetName := canonicalParts(target.Canonical)
	targetName = normalizeID(targetName)
	short := parameterCounts.ReplaceAllString(targetName, "")
	type key struct{ release, effort string }
	type published struct {
		slug  string
		value float64
	}
	values := map[key]published{}
	conflicts := map[key]bool{}
	for _, row := range rows {
		if row.intelligence == nil || !target.publishedNameMatches(row, targetName, short) || !creatorMatchesTarget(namespace, row.creator) {
			continue
		}
		if !validSlug(row.rawSlug) || isLatestAlias(row.normSlug) || *row.intelligence < 0 || *row.intelligence > 100 {
			continue
		}
		displayEffort := row.effort
		if displayEffort == "nonreasoning" {
			displayEffort = "non-reasoning"
		}
		if !aaPublishedEffort(displayEffort) {
			continue
		}
		release := normalizeRelease(row.release)
		if release == "" || validReleaseDate(release) != nil {
			continue
		}
		k := key{release: release, effort: displayEffort}
		if current, ok := values[k]; ok {
			if current.value != *row.intelligence {
				conflicts[k] = true
				continue
			}
			if row.rawSlug >= current.slug {
				continue
			}
		}
		values[k] = published{slug: row.rawSlug, value: *row.intelligence}
	}
	var result []PublishedScore
	for k, value := range values {
		if conflicts[k] {
			continue
		}
		result = append(result, PublishedScore{Key: value.slug, Release: k.release, Effort: k.effort, AA: &value.value})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Release != result[j].Release {
			return result[i].Release > result[j].Release
		}
		return result[i].Effort < result[j].Effort
	})
	if len(result) > 12 {
		result = result[:12]
	}
	return result
}

func aaPublishedEffort(effort string) bool {
	switch effort {
	case "", "low", "medium", "high", "xhigh", "max", "minimal", "off", "reasoning", "non-reasoning":
		return true
	default:
		return false
	}
}

func aaMethod(version float64) string {
	return "AA Intelligence Index v" + strconv.FormatFloat(version, 'f', -1, 64)
}

type aaLevel struct {
	label      string
	normalized string
}

// aaTargetLevels turns Target.Levels into exact effort names. No levels means
// the implicit default, which is kept separate from every named level.
func aaTargetLevels(target Target) ([]aaLevel, error) {
	if len(target.Levels) == 0 {
		return []aaLevel{{label: aaDefaultEffort}}, nil
	}
	seen := make(map[string]string)
	var levels []aaLevel
	for _, raw := range target.Levels {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		normalized := compactKey(raw)
		if normalized == "" {
			continue
		}
		if previous, ok := seen[normalized]; ok {
			if !strings.EqualFold(previous, raw) {
				return nil, fmt.Errorf("levels %q and %q normalize to the same effort", previous, raw)
			}
			continue
		}
		seen[normalized] = raw
		levels = append(levels, aaLevel{label: raw, normalized: normalized})
	}
	if len(levels) == 0 {
		return nil, fmt.Errorf("target %q lists only empty levels", target.Canonical)
	}
	return levels, nil
}

// aaMatch returns the index for one target level. When the target carries a
// release date only rows with that exact date match; a missing date is never
// assumed to be the target's version. Rows without a suffix are the implicit
// default and are never reused for a named level. The creator must agree with
// the target namespace on every row, not only when values tie.
func aaMatch(rows []aaRow, target Target, namespace string, level aaLevel) (float64, bool, error) {
	var candidates []aaRow
	for _, row := range rows {
		if row.effort != level.normalized || isLatestAlias(row.normSlug) {
			continue
		}
		if !creatorMatchesTarget(namespace, row.creator) {
			continue
		}
		switch compareRelease(target.Release, row.release) {
		case releaseEqual:
			candidates = append(candidates, row)
		case releaseUnknown:
			if target.Release == "" {
				candidates = append(candidates, row)
			}
		}
	}
	if len(candidates) == 0 {
		return 0, false, nil
	}

	var value *float64
	for _, row := range candidates {
		if row.intelligence == nil {
			continue
		}
		if value == nil {
			value = row.intelligence
			continue
		}
		if *value != *row.intelligence {
			if resolved, ok := aaExactCreator(candidates, namespace); ok {
				return *resolved, true, nil
			}
			return 0, false, fmt.Errorf("ambiguous values %v and %v", *value, *row.intelligence)
		}
	}
	if value == nil {
		return 0, false, nil
	}
	return *value, true, nil
}

// aaExactCreator resolves a value conflict only when rows with the exact
// (non-aliased) creator name agree.
func aaExactCreator(rows []aaRow, namespace string) (*float64, bool) {
	wanted := normalizeID(namespace)
	if wanted == "" {
		return nil, false
	}
	var value *float64
	for _, row := range rows {
		if row.intelligence == nil || normalizeID(row.creator) != wanted {
			continue
		}
		if value == nil {
			value = row.intelligence
			continue
		}
		if *value != *row.intelligence {
			return nil, false
		}
	}
	return value, value != nil
}

type aaPage struct {
	Tier                     string        `json:"tier"`
	IntelligenceIndexVersion *float64      `json:"intelligence_index_version"`
	Pagination               *aaPagination `json:"pagination"`
	Data                     *[]aaModel    `json:"data"`
}

type aaPagination struct {
	Page       *int  `json:"page"`
	PageSize   *int  `json:"page_size"`
	TotalPages *int  `json:"total_pages"`
	HasMore    *bool `json:"has_more"`
}

type aaModel struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Slug         string          `json:"slug"`
	ReleaseDate  *string         `json:"release_date"`
	ModelCreator *aaModelCreator `json:"model_creator"`
	Evaluations  *aaEvaluations  `json:"evaluations"`
}

type aaModelCreator struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type aaEvaluations struct {
	IntelligenceIndex *float64 `json:"artificial_analysis_intelligence_index"`
	FrontierCodeV20   *float64 `json:"frontiercode_v2_0"`
}

func (p *aaPage) validate(page int) error {
	if strings.TrimSpace(p.Tier) == "" {
		return errors.New("response has no tier")
	}
	if p.IntelligenceIndexVersion == nil {
		return errors.New("response has no intelligence_index_version")
	}
	if err := validNumber(*p.IntelligenceIndexVersion); err != nil {
		return fmt.Errorf("intelligence_index_version: %w", err)
	}
	if *p.IntelligenceIndexVersion < 0 {
		return fmt.Errorf("intelligence_index_version %v is negative", *p.IntelligenceIndexVersion)
	}
	if p.Pagination == nil {
		return errors.New("response has no pagination")
	}
	pg := p.Pagination
	if pg.Page == nil || *pg.Page != page {
		return fmt.Errorf("pagination page is %v, requested %d", pg.Page, page)
	}
	if pg.PageSize == nil || *pg.PageSize < 1 {
		return errors.New("pagination page_size is invalid")
	}
	if pg.TotalPages == nil || *pg.TotalPages < 1 {
		return errors.New("pagination total_pages is invalid")
	}
	if *pg.TotalPages > aaMaxPages {
		return fmt.Errorf("pagination total_pages %d exceeds the %d-page bound", *pg.TotalPages, aaMaxPages)
	}
	if pg.HasMore == nil {
		return errors.New("pagination has no has_more")
	}
	if page > *pg.TotalPages {
		return fmt.Errorf("page %d is past total_pages %d", page, *pg.TotalPages)
	}
	if *pg.HasMore != (page < *pg.TotalPages) {
		return fmt.Errorf("pagination has_more=%v is inconsistent with page %d of %d", *pg.HasMore, page, *pg.TotalPages)
	}
	if p.Data == nil {
		return errors.New("response has no data array")
	}
	if len(*p.Data) > *pg.PageSize {
		return fmt.Errorf("page has %d rows but page_size is %d", len(*p.Data), *pg.PageSize)
	}
	return nil
}

type aaRow struct {
	name         string
	normSlug     string
	rawSlug      string
	effort       string // normalized parenthesized suffix, empty when none
	creator      string
	release      string
	intelligence *float64
}

func fetchAAModels(ctx context.Context, get Fetch) ([]aaRow, map[string]string, float64, error) {
	var rows []aaRow
	malformed := make(map[string]string)
	var version float64
	haveVersion := false
	for page := 1; ; page++ {
		if page > aaMaxPages {
			return nil, nil, 0, fmt.Errorf("artificial analysis: list did not finish within %d pages", aaMaxPages)
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, fmt.Errorf("artificial analysis: %w", err)
		}
		path := aaFreeModelsPath + "?" + url.Values{"page": {strconv.Itoa(page)}}.Encode()
		var response aaPage
		if err := get(ctx, path, &response); err != nil {
			return nil, nil, 0, fmt.Errorf("artificial analysis: GET %s: %w", path, err)
		}
		if err := response.validate(page); err != nil {
			return nil, nil, 0, fmt.Errorf("artificial analysis: GET %s: %w", path, err)
		}
		if !haveVersion {
			version, haveVersion = *response.IntelligenceIndexVersion, true
		} else if version != *response.IntelligenceIndexVersion {
			return nil, nil, 0, fmt.Errorf("artificial analysis: pages disagree on intelligence_index_version %v and %v", version, *response.IntelligenceIndexVersion)
		}
		for _, model := range *response.Data {
			row, err := parseAAModel(model)
			if err != nil {
				// One bad row must not hide the rest of the list.
				if slug := normalizeID(model.Slug); slug != "" {
					if _, exists := malformed[slug]; !exists {
						malformed[slug] = err.Error()
					}
				}
				continue
			}
			rows = append(rows, row)
			if len(rows) > aaMaxRows {
				return nil, nil, 0, fmt.Errorf("artificial analysis: list exceeds %d rows", aaMaxRows)
			}
		}
		if !*response.Pagination.HasMore {
			break
		}
	}
	return rows, malformed, version, nil
}

func parseAAModel(model aaModel) (aaRow, error) {
	if strings.TrimSpace(model.ID) == "" {
		return aaRow{}, errors.New("model has no id")
	}
	if strings.TrimSpace(model.Name) == "" {
		return aaRow{}, fmt.Errorf("model %q has no name", model.ID)
	}
	slug := normalizeID(model.Slug)
	if slug == "" {
		return aaRow{}, fmt.Errorf("model %q has no usable slug", model.ID)
	}
	if model.ModelCreator == nil || strings.TrimSpace(model.ModelCreator.Name) == "" {
		return aaRow{}, fmt.Errorf("model %q has no model_creator name", model.ID)
	}
	if model.Evaluations == nil {
		return aaRow{}, fmt.Errorf("model %q has no evaluations", model.ID)
	}
	row := aaRow{name: normalizeID(model.Name), rawSlug: slug, normSlug: slug, creator: model.ModelCreator.Name}
	if model.ReleaseDate != nil {
		if err := validReleaseDate(*model.ReleaseDate); err != nil {
			return aaRow{}, fmt.Errorf("model %q: %w", model.ID, err)
		}
		row.release = *model.ReleaseDate
	}
	if label, ok := aaEffortLabel(model.Name); ok {
		row.name = normalizeID(model.Name[:strings.LastIndexByte(model.Name, '(')])
		row.effort = compactKey(label)
		if compactKey(label) == "nonreasoning" {
			row.effort = "non-reasoning"
		}
		if row.effort == "" {
			return aaRow{}, fmt.Errorf("model %q has an empty effort label", model.ID)
		}
		if base, slugEffort, ok := aaSlugEffort(slug); ok && slugEffort == row.effort {
			nameBase := strings.TrimSpace(model.Name[:strings.LastIndexByte(model.Name, '(')])
			if normalizeID(nameBase) == base {
				row.normSlug = base
			}
		}
	}
	if model.Evaluations.IntelligenceIndex != nil {
		if err := validNumber(*model.Evaluations.IntelligenceIndex); err != nil {
			return aaRow{}, fmt.Errorf("model %q intelligence index: %w", model.ID, err)
		}
		value := *model.Evaluations.IntelligenceIndex
		row.intelligence = &value
	}
	if model.Evaluations.FrontierCodeV20 != nil {
		if err := validNumber(*model.Evaluations.FrontierCodeV20); err != nil {
			return aaRow{}, fmt.Errorf("model %q frontiercode_v2_0: %w", model.ID, err)
		}
		// No harness or effort binding is supplied, so this number is never
		// projected into Ratings.FC2.
	}
	return row, nil
}

// aaSlugEffort accepts only a final, recognized effort token in a slug. The
// caller additionally requires the model name's trailing effort to agree.
func aaSlugEffort(slug string) (string, string, bool) {
	for _, effort := range []string{"xhigh", "high", "medium", "low", "max", "minimal"} {
		suffix := "-" + effort
		if strings.HasSuffix(slug, suffix) {
			base := strings.TrimSuffix(slug, suffix)
			if base != "" {
				return base, effort, true
			}
		}
	}
	return "", "", false
}

// aaEffortLabel reads a trailing parenthesized label such as "(Max)" from a
// model name. A name without one is the implicit default configuration.
func aaEffortLabel(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if !strings.HasSuffix(name, ")") {
		return "", false
	}
	open := strings.LastIndexByte(name, '(')
	if open < 0 {
		return "", false
	}
	label := strings.TrimSpace(name[open+1 : len(name)-1])
	if strings.HasSuffix(label, ", Default Fallback") {
		label = strings.TrimSpace(strings.TrimSuffix(label, ", Default Fallback"))
	}
	if label == "" {
		return "", false
	}
	return label, true
}
