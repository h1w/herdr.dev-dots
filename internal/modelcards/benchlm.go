package modelcards

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const (
	benchLMFeedPath    = "/v1/feed/models"
	benchLMComparePath = "/v1/compare"
	benchLMModelsPath  = "/v1/models/"
	benchLMMaxKeys     = 100
	benchLMMaxCompare  = 5
	benchLMMaxPages    = 50
	benchLMPageLimit   = 100
	benchLMSurfaceList = "coding,agentic,reasoning,instructionFollowing"
)

// benchLMSurfaceFields maps the public BenchLM surface to the short column in
// the JEV model card.
var benchLMSurfaceFields = []struct{ source, field string }{
	{"coding", "code"},
	{"agentic", "agent"},
	{"reasoning", "reason"},
	{"instructionFollowing", "follow"},
}

// BenchLM reads BenchLM Data's Free model feed for the requested targets.
//
// It batches up to 100 exact canonical model keys per request, asks for the
// four JEV surfaces, follows pagination and treats unmatchedModelKeys as a
// verified miss. A feed item that lacks a release date, evidence or the score
// shape is supplemented from /v1/compare (2 to 5 keys) or, for a lone item,
// /v1/models/{identifier}. Only an exact normalized key is used, never a
// "latest" alias. A rating is assigned only when the target's release date is
// verified whenever the target has one; otherwise the target is left absent.
//
// Per-surface evidenceStatus becomes Score.Estimated unless it is "supported",
// and configurationSensitive becomes Score.Sensitive. Attribution and the
// methodology version are preserved from the source.
func BenchLM(ctx context.Context, get Fetch, targets []Target) (map[string]Ratings, error) {
	if get == nil {
		return nil, errors.New("benchlm: nil Fetch")
	}
	unique, err := uniqueTargets(targets)
	if err != nil {
		return nil, fmt.Errorf("benchlm: %w", err)
	}
	results := make(map[string]Ratings)
	if len(unique) == 0 {
		return results, nil
	}

	byKey := make(map[string][]Target, len(unique))
	var keys []string
	for _, target := range unique {
		key := target.sourceKey()
		// A "latest" alias does not identify one version, so it is never scored.
		if key == "" || isLatestAlias(key) {
			setDiagnostic(target.diagnostic, "rolling_id", "", nil)
			continue
		}
		if _, ok := byKey[key]; !ok {
			keys = append(keys, key)
		}
		byKey[key] = append(byKey[key], target)
	}
	sort.Strings(keys)

	for start := 0; start < len(keys); start += benchLMMaxKeys {
		if err := ctx.Err(); err != nil {
			return results, fmt.Errorf("benchlm: %w", err)
		}
		end := start + benchLMMaxKeys
		if end > len(keys) {
			end = len(keys)
		}
		batch, err := fetchBenchLMBatch(ctx, get, keys[start:end], byKey)
		for canonical, ratings := range batch {
			results[canonical] = ratings
		}
		if err != nil {
			return results, err
		}
	}
	return results, nil
}

func isLatestAlias(key string) bool {
	key = normalizeID(key)
	return key == "latest" || strings.HasSuffix(key, "-latest") || strings.Contains(key, "-latest-")
}

func benchLMFeedPathFor(keys []string, offset int) string {
	q := url.Values{}
	q.Set("modelKeys", strings.Join(keys, ","))
	q.Set("surfaces", benchLMSurfaceList)
	q.Set("limit", strconv.Itoa(benchLMPageLimit))
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	return benchLMFeedPath + "?" + q.Encode()
}

type benchLMError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type benchLMPagination struct {
	Offset     *int `json:"offset"`
	Limit      *int `json:"limit"`
	Total      *int `json:"total"`
	NextOffset *int `json:"nextOffset"`
}

type benchLMSurface struct {
	Score                  *float64 `json:"score"`
	EvidenceStatus         string   `json:"evidenceStatus"`
	ConfigurationSensitive bool     `json:"configurationSensitive"`
	Version                string   `json:"version"`
}

type benchLMFeedItem struct {
	ModelKey      string                    `json:"modelKey"`
	Name          string                    `json:"name"`
	Creator       string                    `json:"creator"`
	ReleaseDate   string                    `json:"releaseDate"`
	Surfaces      map[string]benchLMSurface `json:"surfaces"`
	SurfaceScores map[string]benchLMSurface `json:"surfaceScores"`
}

type benchLMFeedPage struct {
	Items              *[]benchLMFeedItem `json:"items"`
	Pagination         *benchLMPagination `json:"pagination"`
	UnmatchedModelKeys *[]string          `json:"unmatchedModelKeys"`
	Attribution        string             `json:"attribution"`
	DataAsOf           string             `json:"dataAsOf"`
	MethodologyVersion string             `json:"methodologyVersion"`
	Error              *benchLMError      `json:"error"`
}

func (p *benchLMFeedPage) validate(offset int) error {
	if p.Error != nil {
		return fmt.Errorf("source error %s: %s", p.Error.Code, p.Error.Message)
	}
	if p.Items == nil {
		return errors.New("response has no items array")
	}
	if p.Pagination == nil {
		return errors.New("response has no pagination")
	}
	pg := p.Pagination
	if pg.Offset != nil && *pg.Offset != offset {
		return fmt.Errorf("pagination offset is %d, requested %d", *pg.Offset, offset)
	}
	if pg.Limit != nil && (*pg.Limit < 1 || *pg.Limit > 250) {
		return fmt.Errorf("pagination limit %d is outside 1..250", *pg.Limit)
	}
	if pg.Total != nil && *pg.Total < 0 {
		return fmt.Errorf("pagination total %d is negative", *pg.Total)
	}
	if pg.NextOffset != nil {
		if *pg.NextOffset <= offset {
			return fmt.Errorf("pagination does not advance: offset %d, nextOffset %d", offset, *pg.NextOffset)
		}
		if *pg.NextOffset > 10000 {
			return fmt.Errorf("pagination nextOffset %d is outside the documented range", *pg.NextOffset)
		}
	}
	return nil
}

type benchLMResponseMeta struct {
	asOf        string
	attribution string
	version     string
}

func (m *benchLMResponseMeta) merge(asOf, attribution, version string) error {
	if next := strings.TrimSpace(asOf); next != "" && m.asOf == "" {
		m.asOf = next
	}
	if next := strings.TrimSpace(attribution); next != "" && m.attribution == "" {
		m.attribution = next
	}
	merged, err := mergeVersion(m.version, version)
	if err != nil {
		return err
	}
	m.version = merged
	return nil
}

func fetchBenchLMBatch(ctx context.Context, get Fetch, keys []string, byKey map[string][]Target) (map[string]Ratings, error) {
	sent := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		sent[key] = struct{}{}
	}

	items := make(map[string]*benchLMFeedItem)
	unmatched := make(map[string]struct{})
	var meta benchLMResponseMeta
	offset := 0
	for page := 0; ; page++ {
		if page >= benchLMMaxPages {
			return nil, fmt.Errorf("benchlm: feed did not finish within %d pages", benchLMMaxPages)
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("benchlm: %w", err)
		}
		path := benchLMFeedPathFor(keys, offset)
		var response benchLMFeedPage
		if err := get(ctx, path, &response); err != nil {
			return nil, fmt.Errorf("benchlm: GET %s: %w", path, err)
		}
		if err := response.validate(offset); err != nil {
			return nil, fmt.Errorf("benchlm: GET %s: %w", path, err)
		}
		if err := meta.merge(response.DataAsOf, response.Attribution, response.MethodologyVersion); err != nil {
			return nil, fmt.Errorf("benchlm: GET %s: %w", path, err)
		}
		if response.UnmatchedModelKeys != nil {
			for _, key := range *response.UnmatchedModelKeys {
				normalized := normalizeID(key)
				if _, ok := sent[normalized]; !ok {
					return nil, fmt.Errorf("benchlm: response reported unrequested unmatched key %q", key)
				}
				unmatched[normalized] = struct{}{}
			}
		}
		for _, item := range *response.Items {
			key := normalizeID(item.ModelKey)
			if _, ok := sent[key]; !ok {
				return nil, fmt.Errorf("benchlm: feed returned unrequested model %q", item.ModelKey)
			}
			if err := validReleaseDate(item.ReleaseDate); err != nil {
				return nil, fmt.Errorf("benchlm: model %q: %w", item.ModelKey, err)
			}
			if _, ok := items[key]; ok {
				return nil, fmt.Errorf("benchlm: feed returned model %q twice", item.ModelKey)
			}
			// The live feed uses surfaceScores. Older payloads use surfaces.
			// A present null is a known gap, not an omitted field. Resolve both
			// spellings before deciding whether a detail request is necessary.
			if item.SurfaceScores != nil {
				merged, err := mergeRankings(item.Surfaces, item.SurfaceScores)
				if err != nil {
					return nil, fmt.Errorf("benchlm: model %q: %w", key, err)
				}
				item.Surfaces = merged
			}
			copied := item
			items[key] = &copied
		}
		if response.Pagination.NextOffset == nil {
			break
		}
		offset = *response.Pagination.NextOffset
	}

	for key := range sent {
		_, haveItem := items[key]
		_, haveUnmatched := unmatched[key]
		switch {
		case haveItem && haveUnmatched:
			return nil, fmt.Errorf("benchlm: model %q was both returned and reported unmatched", key)
		case !haveItem && !haveUnmatched:
			return nil, fmt.Errorf("benchlm: feed did not account for requested key %q", key)
		}
		if haveUnmatched {
			for _, target := range byKey[key] {
				setDiagnostic(target.diagnostic, "not_listed", "", nil)
			}
		}
	}

	results := make(map[string]Ratings)
	// Assign targets whose feed item is already complete.
	var supplementKeys []string
	for _, key := range keys {
		item := items[key]
		if item == nil {
			continue
		}
		needsSupplement := false
		for _, target := range byKey[key] {
			if needsBenchLMSupplement(item, target) {
				needsSupplement = true
				break
			}
		}
		if needsSupplement {
			supplementKeys = append(supplementKeys, key)
			continue
		}
		for _, target := range byKey[key] {
			ratings, ok, err := benchLMTargetRatings(target, key, item, nil, meta, benchLMResponseMeta{})
			if err != nil {
				return results, fmt.Errorf("benchlm: model %q: %w", key, err)
			}
			if ok {
				results[target.resultKey()] = ratings
			}
		}
	}

	supplements, supplementMeta, supplementErr := fetchBenchLMSupplements(ctx, get, supplementKeys)
	for _, key := range supplementKeys {
		extra, ok := supplements[key]
		if !ok {
			continue
		}
		item := items[key]
		for _, target := range byKey[key] {
			ratings, matched, err := benchLMTargetRatings(target, key, item, extra, meta, supplementMeta)
			if err != nil {
				return results, fmt.Errorf("benchlm: model %q: %w", key, err)
			}
			if matched {
				results[target.resultKey()] = ratings
			}
		}
	}
	if supplementErr != nil {
		return results, supplementErr
	}
	return results, nil
}

// needsBenchLMSupplement reports whether the feed left something the target
// depends on unstated: a release date, any usable surface shape, or evidence
// for a score.
func needsBenchLMSupplement(item *benchLMFeedItem, target Target) bool {
	if target.Release != "" && strings.TrimSpace(item.ReleaseDate) == "" {
		return true
	}
	// An omitted column or missing evidence requires a separate lookup.
	for _, surface := range benchLMSurfaceFields {
		value, ok := surfaceByName(item.Surfaces, surface.source)
		if !ok {
			return true
		}
		if value.Score != nil && strings.TrimSpace(value.EvidenceStatus) == "" {
			return true
		}
	}
	return false
}

type benchLMModel struct {
	ModelKey          string                    `json:"modelKey"`
	CanonicalModelKey string                    `json:"canonicalModelKey"`
	Slug              string                    `json:"slug"`
	Name              string                    `json:"name"`
	Creator           string                    `json:"creator"`
	ReleaseDate       string                    `json:"releaseDate"`
	Rankings          map[string]benchLMSurface `json:"rankings"`
}

type benchLMCompareResponse struct {
	DataAsOf           string         `json:"dataAsOf"`
	Attribution        string         `json:"attribution"`
	MethodologyVersion string         `json:"methodologyVersion"`
	Models             []benchLMModel `json:"models"`
	Error              *benchLMError  `json:"error"`
}

type benchLMSingleRankingsEnvelope struct {
	Model    benchLMModel `json:"model"`
	Rankings []struct {
		Surface string `json:"surface"`
		benchLMSurface
	} `json:"rankings"`
	Attribution        string `json:"attribution"`
	DataAsOf           string `json:"dataAsOf"`
	MethodologyVersion string `json:"methodologyVersion"`
}

type benchLMSingleResponse struct {
	benchLMModel
	Model              *benchLMModel   `json:"model"`
	DataAsOf           string          `json:"dataAsOf"`
	Attribution        string          `json:"attribution"`
	MethodologyVersion string          `json:"methodologyVersion"`
	Error              *benchLMError   `json:"error"`
	Rankings           json.RawMessage `json:"rankings"`
}

func fetchBenchLMSupplements(ctx context.Context, get Fetch, keys []string) (map[string]*benchLMModel, benchLMResponseMeta, error) {
	models := make(map[string]*benchLMModel, len(keys))
	var meta benchLMResponseMeta
	for start := 0; start < len(keys); start += benchLMMaxCompare {
		if err := ctx.Err(); err != nil {
			return models, meta, fmt.Errorf("benchlm: %w", err)
		}
		end := start + benchLMMaxCompare
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]
		var (
			chunkModels map[string]*benchLMModel
			chunkMeta   benchLMResponseMeta
			err         error
		)
		if len(chunk) == 1 {
			chunkModels, chunkMeta, err = fetchBenchLMSingle(ctx, get, chunk[0])
		} else {
			chunkModels, chunkMeta, err = fetchBenchLMCompare(ctx, get, chunk)
		}
		if err != nil {
			return models, meta, err
		}
		for key, model := range chunkModels {
			if previous, ok := models[key]; ok && !sameBenchLMModel(previous, model) {
				return models, meta, fmt.Errorf("benchlm: model %q changed between supplement requests", key)
			}
			models[key] = model
		}
		if err := meta.merge(chunkMeta.asOf, chunkMeta.attribution, chunkMeta.version); err != nil {
			return models, meta, fmt.Errorf("benchlm: %w", err)
		}
	}
	return models, meta, nil
}

func fetchBenchLMCompare(ctx context.Context, get Fetch, keys []string) (map[string]*benchLMModel, benchLMResponseMeta, error) {
	q := url.Values{}
	q.Set("modelKeys", strings.Join(keys, ","))
	path := benchLMComparePath + "?" + q.Encode()
	var response benchLMCompareResponse
	if err := get(ctx, path, &response); err != nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: %w", path, err)
	}
	if response.Error != nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: source error %s: %s", path, response.Error.Code, response.Error.Message)
	}
	if response.Models == nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: response has no models array", path)
	}
	byKey := make(map[string]*benchLMModel, len(response.Models))
	for i := range response.Models {
		model := &response.Models[i]
		key := normalizeID(model.ModelKey)
		if key == "" {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: model has no modelKey", path)
		}
		if err := validReleaseDate(model.ReleaseDate); err != nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: model %q: %w", path, model.ModelKey, err)
		}
		if previous, ok := byKey[key]; ok && !sameBenchLMModel(previous, model) {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: conflicting rows for model %q", path, model.ModelKey)
		}
		byKey[key] = model
	}
	out := make(map[string]*benchLMModel, len(keys))
	for _, key := range keys {
		model := byKey[key]
		if model == nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: response did not include requested model %q", path, key)
		}
		out[key] = model
	}
	meta := benchLMResponseMeta{
		asOf:        response.DataAsOf,
		attribution: response.Attribution,
		version:     response.MethodologyVersion,
	}
	return out, meta, nil
}

func fetchBenchLMSingle(ctx context.Context, get Fetch, key string) (map[string]*benchLMModel, benchLMResponseMeta, error) {
	path := benchLMModelsPath + url.PathEscape(key)
	var response benchLMSingleResponse
	if err := get(ctx, path, &response); err != nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: %w", path, err)
	}
	if response.Error != nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: source error %s: %s", path, response.Error.Code, response.Error.Message)
	}
	model := response.benchLMModel
	meta := benchLMResponseMeta{asOf: response.DataAsOf, attribution: response.Attribution, version: response.MethodologyVersion}
	var rankingShape map[string]json.RawMessage
	if len(response.Rankings) > 0 && string(response.Rankings) != "null" {
		if err := json.Unmarshal(response.Rankings, &rankingShape); err != nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: malformed rankings: %w", path, err)
		}
	}
	_, hasModel := rankingShape["model"]
	_, hasRows := rankingShape["rankings"]
	if hasModel || hasRows {
		var envelope benchLMSingleRankingsEnvelope
		if err := json.Unmarshal(response.Rankings, &envelope); err != nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: malformed rankings: %w", path, err)
		}
		if !hasModel || !hasRows || envelope.Rankings == nil || envelope.Model.ModelKey == "" && envelope.Model.CanonicalModelKey == "" {
			return nil, benchLMResponseMeta{}, errors.New("benchlm: malformed nested rankings envelope")
		}
		nested := envelope.Model
		if len(nested.Rankings) > 0 {
			return nil, benchLMResponseMeta{}, errors.New("benchlm: nested model contains a second rankings map")
		}
		nested.Rankings = make(map[string]benchLMSurface)
		for _, row := range envelope.Rankings {
			if row.Surface == "" {
				return nil, benchLMResponseMeta{}, errors.New("benchlm: ranking has no surface")
			}
			if _, exists := nested.Rankings[row.Surface]; exists {
				return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: duplicate ranking %q", row.Surface)
			}
			nested.Rankings[row.Surface] = row.benchLMSurface
		}
		merged, err := mergeBenchLMRecords(model, nested)
		if err != nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: %w", err)
		}
		model = merged
		meta = benchLMResponseMeta{asOf: envelope.DataAsOf, attribution: envelope.Attribution, version: envelope.MethodologyVersion}
	} else if len(response.Rankings) > 0 && string(response.Rankings) != "null" {
		if err := json.Unmarshal(response.Rankings, &model.Rankings); err != nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: malformed rankings: %w", path, err)
		}
	}
	if response.Model != nil {
		merged, err := mergeBenchLMRecords(model, *response.Model)
		if err != nil {
			return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: %w", path, err)
		}
		model = merged
	}
	model, err := mergeBenchLMRecords(model, benchLMModel{})
	if err != nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: %w", path, err)
	}
	if normalizeID(model.ModelKey) != key {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: response is for model %q", path, model.ModelKey)
	}
	if err := validReleaseDate(model.ReleaseDate); err != nil {
		return nil, benchLMResponseMeta{}, fmt.Errorf("benchlm: GET %s: %w", path, err)
	}
	return map[string]*benchLMModel{key: &model}, meta, nil
}

func mergeBenchLMRecords(a, b benchLMModel) (benchLMModel, error) {
	out := a
	for _, field := range []struct {
		name string
		a    *string
		b    *string
	}{
		{"modelKey", &out.ModelKey, &b.ModelKey},
		{"canonicalModelKey", &out.CanonicalModelKey, &b.CanonicalModelKey},
		{"slug", &out.Slug, &b.Slug},
		{"name", &out.Name, &b.Name},
		{"creator", &out.Creator, &b.Creator},
		{"releaseDate", &out.ReleaseDate, &b.ReleaseDate},
	} {
		switch {
		case *field.a == "":
			*field.a = *field.b
		case *field.b != "" && *field.a != *field.b:
			return benchLMModel{}, fmt.Errorf("conflicting %s %q and %q", field.name, *field.a, *field.b)
		}
	}
	if out.ModelKey == "" {
		out.ModelKey = out.CanonicalModelKey
	}
	if out.CanonicalModelKey == "" {
		out.CanonicalModelKey = out.ModelKey
	}
	if normalizeID(out.CanonicalModelKey) != normalizeID(out.ModelKey) {
		return benchLMModel{}, fmt.Errorf("conflicting modelKey %q and canonicalModelKey %q", out.ModelKey, out.CanonicalModelKey)
	}
	merged, err := mergeRankings(out.Rankings, b.Rankings)
	if err != nil {
		return benchLMModel{}, err
	}
	out.Rankings = merged
	return out, nil
}

func mergeRankings(a, b map[string]benchLMSurface) (map[string]benchLMSurface, error) {
	if len(a) == 0 && len(b) == 0 {
		return nil, nil
	}
	out := make(map[string]benchLMSurface, len(a)+len(b))
	for name, value := range a {
		out[compactKey(name)] = value
	}
	for name, value := range b {
		key := compactKey(name)
		previous, ok := out[key]
		if !ok {
			out[key] = value
			continue
		}
		merged, err := mergeBenchLMSurfaces(previous, value)
		if err != nil {
			return nil, fmt.Errorf("surface %s: %w", name, err)
		}
		out[key] = merged
	}
	return out, nil
}

func mergeBenchLMSurfaces(a, b benchLMSurface) (benchLMSurface, error) {
	var out benchLMSurface
	switch {
	case a.Score != nil && b.Score != nil:
		if *a.Score != *b.Score {
			return benchLMSurface{}, fmt.Errorf("conflicting scores %v and %v", *a.Score, *b.Score)
		}
		out.Score = a.Score
	case a.Score != nil || b.Score != nil:
		return benchLMSurface{}, errors.New("one source has a score and the other has null")
	}
	switch {
	case a.EvidenceStatus == "":
		out.EvidenceStatus = b.EvidenceStatus
	case b.EvidenceStatus == "":
		out.EvidenceStatus = a.EvidenceStatus
	case strings.EqualFold(a.EvidenceStatus, b.EvidenceStatus):
		out.EvidenceStatus = a.EvidenceStatus
	default:
		return benchLMSurface{}, fmt.Errorf("conflicting evidence status %q and %q", a.EvidenceStatus, b.EvidenceStatus)
	}
	out.ConfigurationSensitive = a.ConfigurationSensitive || b.ConfigurationSensitive
	version, err := mergeVersion(a.Version, b.Version)
	if err != nil {
		return benchLMSurface{}, err
	}
	out.Version = version
	return out, nil
}

type benchLMMergedModel struct {
	release         string
	creator         string
	creatorConflict bool
	surfaces        map[string]benchLMSurface // compact surface name
}

func mergeBenchLMModel(item *benchLMFeedItem, extra *benchLMModel) (benchLMMergedModel, error) {
	merged := benchLMMergedModel{
		release:  item.ReleaseDate,
		creator:  item.Creator,
		surfaces: make(map[string]benchLMSurface),
	}
	for name, value := range item.Surfaces {
		merged.surfaces[compactKey(name)] = value
	}
	if extra == nil {
		return merged, nil
	}
	if err := validReleaseDate(extra.ReleaseDate); err != nil {
		return benchLMMergedModel{}, err
	}
	switch {
	case merged.release == "":
		merged.release = extra.ReleaseDate
	case extra.ReleaseDate != "" && normalizeRelease(merged.release) != normalizeRelease(extra.ReleaseDate):
		return benchLMMergedModel{}, fmt.Errorf("conflicting release dates %q and %q", merged.release, extra.ReleaseDate)
	}
	switch {
	case merged.creator == "":
		merged.creator = extra.Creator
	case extra.Creator != "" && !creatorsCompatible(merged.creator, extra.Creator):
		merged.creatorConflict = true
	}
	for name, value := range extra.Rankings {
		key := compactKey(name)
		previous, ok := merged.surfaces[key]
		if !ok {
			merged.surfaces[key] = value
			continue
		}
		combined, err := mergeBenchLMSurfaces(previous, value)
		if err != nil {
			return benchLMMergedModel{}, fmt.Errorf("surface %s: %w", name, err)
		}
		merged.surfaces[key] = combined
	}
	return merged, nil
}

func benchLMTargetRatings(target Target, key string, item *benchLMFeedItem, extra *benchLMModel, meta, extraMeta benchLMResponseMeta) (Ratings, bool, error) {
	if isLatestAlias(key) || isLatestAlias(item.ModelKey) || (extra != nil && isLatestAlias(extra.ModelKey)) {
		return Ratings{}, false, nil
	}
	merged, err := mergeBenchLMModel(item, extra)
	if err != nil {
		return Ratings{}, false, err
	}
	if merged.creatorConflict {
		setDiagnostic(target.diagnostic, "creator_mismatch", "", nil)
		return Ratings{}, false, nil
	}
	namespace, leaf := canonicalParts(target.Canonical)
	if !creatorMatchesTarget(namespace, merged.creator) {
		setDiagnostic(target.diagnostic, "creator_mismatch", "", nil)
		return Ratings{}, false, nil
	}
	// A target with a release date is only scored when the source confirms
	// that exact date. A missing date is not filled in from another model.
	if target.Release != "" && merged.release == "" {
		setDiagnostic(target.diagnostic, "no_release", "", nil)
		return Ratings{}, false, nil
	}
	dateMismatch := compareRelease(target.Release, merged.release) == releaseDiffers
	if dateMismatch {
		setDiagnostic(target.diagnostic, "release_mismatch", normalizeRelease(merged.release), nil)
		// A slug can be reused by an entirely new checkpoint. The display
		// name must independently agree before showing an older observation.
		_, _, pinned := datedCanonical(target.Canonical, target.Release)
		if pinned || target.diagnostic == nil || normalizeID(item.Name) != normalizeID(leaf) {
			return Ratings{}, false, nil
		}
	}

	ratings := Ratings{Base: make(map[string]Score)}
	ratings.AsOf = firstNonEmpty(extraMeta.asOf, meta.asOf)
	ratings.Attribution = firstNonEmpty(extraMeta.attribution, meta.attribution)
	version, err := mergeVersion(meta.version, extraMeta.version)
	if err != nil {
		return Ratings{}, false, err
	}
	for _, surface := range benchLMSurfaceFields {
		value := merged.surfaces[compactKey(surface.source)]
		version, err = mergeVersion(version, value.Version)
		if err != nil {
			return Ratings{}, false, err
		}
		if value.Score == nil || *value.Score < 0 || *value.Score > 100 {
			continue
		}
		score := Score{Value: *value.Score}
		if !strings.EqualFold(value.EvidenceStatus, "supported") {
			score.Estimated = true
		}
		score.Sensitive = value.ConfigurationSensitive
		ratings.Base[surface.field] = score
	}
	ratings.Method = version
	if len(ratings.Base) == 0 {
		setDiagnostic(target.diagnostic, "no_scores", normalizeRelease(merged.release), nil)
		return Ratings{}, false, nil
	}
	if dateMismatch {
		target.diagnostic.publishBench(key, normalizeRelease(merged.release), ratings)
		return Ratings{}, false, nil
	}
	return ratings, true, nil
}

func (d *sourceDiagnostic) publishBench(key, release string, ratings Ratings) {
	d.Published = append(d.Published, PublishedScore{Key: key, Release: release, Base: ratings.Base})
	d.asOf, d.method, d.attribution = ratings.AsOf, ratings.Method, ratings.Attribution
}

func surfaceByName(surfaces map[string]benchLMSurface, name string) (benchLMSurface, bool) {
	want := compactKey(name)
	for key, value := range surfaces {
		if compactKey(key) == want {
			return value, true
		}
	}
	return benchLMSurface{}, false
}

func sameBenchLMModel(a, b *benchLMModel) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ModelKey != b.ModelKey || a.Slug != b.Slug || a.Name != b.Name ||
		a.Creator != b.Creator || a.ReleaseDate != b.ReleaseDate ||
		len(a.Rankings) != len(b.Rankings) {
		return false
	}
	for name, left := range a.Rankings {
		right, ok := surfaceByName(b.Rankings, name)
		if !ok || !sameBenchLMSurface(left, right) {
			return false
		}
	}
	return true
}

func sameBenchLMSurface(a, b benchLMSurface) bool {
	return sameFloat(a.Score, b.Score) &&
		a.EvidenceStatus == b.EvidenceStatus &&
		a.ConfigurationSensitive == b.ConfigurationSensitive &&
		a.Version == b.Version
}
