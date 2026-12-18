package modelcards

import (
	"context"
	"net/url"
	"testing"
)

func TestBenchCandidatesVerifiedExamples(t *testing.T) {
	cases := []struct{ canonical, release, key, slug, name, creator, ref string }{
		{"deepseek/deepseek-v4.1-flash-1017", "2026-10-17", "deepseek-v4-1-flash", "deepseek-v4-1-flash", "DeepSeek V4.1 Flash 1017", "DeepSeek", ""},
		{"nvidia/nemotron-3-ultra-550b-a55b", "2026-06-04", "nemotron-3-ultra-500b", "nemotron-3-ultra", "Nemotron 3 Ultra", "NVIDIA", "nvidia/NVIDIA-Nemotron-3-Ultra-550B-A55B-BF16"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			called := 0
			get := func(_ context.Context, path string, dst any) error {
				called++
				u, err := url.Parse(path)
				if err != nil {
					t.Fatal(err)
				}
				if u.Path != "/v1/models" || u.Query().Get("limit") != "25" {
					t.Fatalf("path %q", path)
				}
				p := dst.(*benchDiscoveryPage)
				zero, limit, total := 0, 25, 1
				p.Pagination = &benchDiscoveryPagination{Offset: &zero, Limit: &limit, Total: &total}
				items := []benchDiscoveryItem{{CanonicalModelKey: tc.key, Slug: tc.slug, Creator: tc.creator, Name: tc.name, ReleaseDate: tc.release, Sources: []benchDiscoverySource{{URL: "https://huggingface.co/" + tc.ref, Kind: "release-reference"}}}}
				p.Items = &items
				return nil
			}
			got, err := benchCandidates(context.Background(), get, Target{Canonical: tc.canonical, Release: tc.release})
			if err != nil {
				t.Fatal(err)
			}
			if called != 1 || len(got) != 1 {
				t.Fatalf("called=%d got=%+v", called, got)
			}
			if got[0].Key != "benchlm/"+tc.key || got[0].Release != tc.release {
				t.Fatalf("candidate %+v", got[0])
			}
		})
	}
}

func TestBenchCandidatesRejectsWeakEvidence(t *testing.T) {
	for _, mutate := range []func(*benchDiscoveryItem){
		func(i *benchDiscoveryItem) { i.Creator = "Other" },
		func(i *benchDiscoveryItem) { i.ReleaseDate = "2026-10-18" },
		func(i *benchDiscoveryItem) {
			i.Name = "Unrelated Display"
			i.Sources[0].URL = "https://huggingface.co.evil/deepseek/DeepSeek-V4.1-Flash-1017"
		},
		func(i *benchDiscoveryItem) { i.Name = "Unrelated Display"; i.Sources = nil },
	} {
		t.Run("reject", func(t *testing.T) {
			get := func(_ context.Context, _ string, dst any) error {
				p := dst.(*benchDiscoveryPage)
				z, l, n := 0, 25, 1
				p.Pagination = &benchDiscoveryPagination{Offset: &z, Limit: &l, Total: &n}
				is := []benchDiscoveryItem{{CanonicalModelKey: "deepseek-v4-1-flash", Slug: "deepseek-v4-1-flash", Creator: "DeepSeek", Name: "DeepSeek V4.1 Flash 1017", ReleaseDate: "2026-10-17", Sources: []benchDiscoverySource{{URL: "https://huggingface.co/deepseek/DeepSeek-V4.1-Flash-1017", Kind: "release-reference"}}}}
				mutate(&is[0])
				p.Items = &is
				return nil
			}
			got, err := benchCandidates(context.Background(), get, Target{Canonical: "deepseek/deepseek-v4.1-flash-1017", Release: "2026-10-17"})
			if err != nil || len(got) != 0 {
				t.Fatalf("got=%v err=%v", got, err)
			}
		})
	}
}

func TestBenchCandidatesRejectsShortNameWithoutReference(t *testing.T) {
	get := func(_ context.Context, _ string, dst any) error {
		p := dst.(*benchDiscoveryPage)
		z, l, n := 0, 25, 1
		p.Pagination = &benchDiscoveryPagination{Offset: &z, Limit: &l, Total: &n}
		items := []benchDiscoveryItem{{CanonicalModelKey: "nemotron-3-ultra-500b", Slug: "nemotron-3-ultra", Creator: "NVIDIA", Name: "Nemotron 3 Ultra", ReleaseDate: "2026-06-04"}}
		p.Items = &items
		return nil
	}
	got, err := benchCandidates(context.Background(), get, Target{Canonical: "nvidia/nemotron-3-ultra-550b-a55b", Release: "2026-06-04"})
	if err != nil || len(got) != 0 {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestBenchSearchQuery(t *testing.T) {
	for in, want := range map[string]string{"deepseek-v4.1-flash-1017": "deepseek v4.1 flash", "nemotron-3-ultra-550b-a55b": "nemotron 3 ultra", "beam-1.0-501b-a23b": "beam 1.0"} {
		if got := benchSearchQuery(in, "2026-10-17"); got != want {
			t.Errorf("%s: %q != %q", in, got, want)
		}
	}
}

func TestBenchCandidatesReferenceOnlyOnExactDisplayNameDateMismatch(t *testing.T) {
	get := func(_ context.Context, _ string, dst any) error {
		p := dst.(*benchDiscoveryPage)
		z, l, n := 0, 25, 1
		p.Pagination = &benchDiscoveryPagination{Offset: &z, Limit: &l, Total: &n}
		items := []benchDiscoveryItem{{CanonicalModelKey: "reflection-beam", Creator: "Reflection AI", Name: "Beam 1.0 501B-A23B", ReleaseDate: "2026-10-16"}}
		p.Items = &items
		return nil
	}
	d := &sourceDiagnostic{}
	got, err := benchCandidates(context.Background(), get, Target{Canonical: "reflection/beam-1.0-501b-a23b", Release: "2026-12-01", diagnostic: d})
	if err != nil || len(got) != 1 || got[0].Key != "benchlm/reflection-beam" || got[0].Release != "2026-10-16" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestBenchCandidatesDoesNotReferenceConflictingDatedCanonical(t *testing.T) {
	get := func(_ context.Context, _ string, dst any) error {
		p := dst.(*benchDiscoveryPage)
		z, l, n := 0, 25, 1
		p.Pagination = &benchDiscoveryPagination{Offset: &z, Limit: &l, Total: &n}
		items := []benchDiscoveryItem{{CanonicalModelKey: "deepseek-v4-1-flash", Creator: "DeepSeek", Name: "DeepSeek V4.1 Flash 1017", ReleaseDate: "2026-10-18"}}
		p.Items = &items
		return nil
	}
	got, err := benchCandidates(context.Background(), get, Target{Canonical: "deepseek/deepseek-v4.1-flash-1017", Release: "2026-10-17"})
	if err != nil || len(got) != 0 {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestBenchCandidatesRejectsAmbiguousOrQuantizedReference(t *testing.T) {
	for _, names := range [][]string{{"Beam 1.0 501B-A23B", "Beam 1.0 501B-A23B"}, {"Beam 1.0 501B-A23B FP8"}} {
		get := func(_ context.Context, _ string, dst any) error {
			p := dst.(*benchDiscoveryPage)
			z, l, n := 0, 25, len(names)
			p.Pagination = &benchDiscoveryPagination{Offset: &z, Limit: &l, Total: &n}
			items := make([]benchDiscoveryItem, 0, n)
			for i, name := range names {
				items = append(items, benchDiscoveryItem{CanonicalModelKey: []string{"reflection-beam", "reflection-beam-fp8"}[i%2], Creator: "Reflection", Name: name, ReleaseDate: "2026-10-16"})
			}
			p.Items = &items
			return nil
		}
		got, err := benchCandidates(context.Background(), get, Target{Canonical: "reflection/beam-1.0-501b-a23b", Release: "2026-12-01"})
		if err != nil || len(got) != 0 {
			t.Fatalf("names=%v got=%v err=%v", names, got, err)
		}
	}
}
