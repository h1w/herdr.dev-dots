package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/modelcards"
)

// Routes with the same model can have different limits on each account.
// Keep only facts valid for every eligible account for this particular effort.
type cardFacts struct {
	tier       string
	ctx, out   int64
	image      string
	lowReserve bool
	scores     map[string]float64
}

func (m *OrchestratorModel) addFacts(snap ModelInfoSnap, levels []string) {
	m.addRouteFacts(snap, levels, false)
}

func (m *OrchestratorModel) addRouteFacts(snap ModelInfoSnap, levels []string, lowReserve bool) {
	if m.localFacts == nil {
		m.localFacts = map[string]cardFacts{}
	}
	if len(levels) == 0 {
		levels = []string{""}
	}
	// Routing can require quota for an unpriced model. That precaution is
	// not evidence of a paid tier in the provider's catalog.
	tier := "?"
	switch {
	case isModelFree(snap):
		tier = "free"
	case snap.IsFree != nil,
		snap.InputPricePer1M != nil && *snap.InputPricePer1M > 0,
		snap.OutputPricePer1M != nil && *snap.OutputPricePer1M > 0:
		tier = "paid"
	}
	image := "?"
	if len(snap.InputModalities) > 0 {
		image = "0"
		if slices.Contains(snap.InputModalities, "image") {
			image = "1"
		}
	}
	for _, level := range levels {
		f := cardFacts{tier: tier, ctx: snap.ContextWindow, out: snap.MaxOutputTokens, image: image, lowReserve: lowReserve}
		if prev, exists := m.localFacts[level]; exists {
			// A choice can run on any eligible account for this effort. Only
			// signal scarcity when every one has a known low reserve.
			f.lowReserve = prev.lowReserve && f.lowReserve
			if prev.tier != f.tier {
				f.tier = "?"
			}
			if prev.image != f.image {
				f.image = "?"
			}
			if prev.ctx != f.ctx {
				f.ctx = 0
			}
			if prev.out != f.out {
				f.out = 0
			}
		}
		m.localFacts[level] = f
	}
}

func tokenLimit(n int64) string {
	if n <= 0 {
		return "?"
	}
	return strconv.FormatInt(n, 10)
}

func (f cardFacts) describe(h, id string) string {
	limit := "ctx"
	if h == "opencode" && strings.HasPrefix(id, "google/") {
		limit = "in"
	}
	desc := fmt.Sprintf("%s %s=%s out=%s image=%s", f.tier, limit, tokenLimit(f.ctx), tokenLimit(f.out), f.image)
	if f.lowReserve {
		desc += " reserve=low"
	}
	return desc
}

func attachModelCards(p Paths, catalog OrchestratorCatalog) {
	if !catalog.JevAutoSelect {
		return
	}
	// No network access, lock or refresh here. A missing or unreadable cache
	// still leaves all facts from the effective Pool catalog intact.
	db, _ := cardStore(p).Load()
	fillModelCards(db, time.Now(), catalog)
}

func fillModelCards(db *modelcards.Database, now time.Time, catalog OrchestratorCatalog) {
	for h, models := range catalog.ModelsByHarness {
		for i := range models {
			m := &models[i]
			route := modelcards.Route{Harness: h, Model: m.ID}
			m.CardCriteria = make(map[string]string, len(m.localFacts))
			for level, facts := range m.localFacts {
				m.CardCriteria[level], facts.scores = db.DescribeWithScores(route, level, facts.describe(h, m.ID), now)
				m.localFacts[level] = facts
			}
		}
	}
}
