package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/store"
)

type ontologyTestBook struct {
	chapters        map[string]string
	patchedChapters []string
	graphJSON       string
	queryErr        error
	updateErr       error
	queryCalls      int
	updateCalls     int
	lastUpdateArgs  map[string]any
}

func (b *ontologyTestBook) Search(_ context.Context, _ string) (string, error) {
	return `{"matches":[]}`, nil
}

func (b *ontologyTestBook) TableOfContents(_ context.Context) (string, error) {
	return `{"chapters":[{"slug":"01-team","title":"Team"}]}`, nil
}

func (b *ontologyTestBook) ReadChapter(_ context.Context, slug string) (string, error) {
	if raw, ok := b.chapters[slug]; ok {
		return raw, nil
	}
	return `{"slug":"` + slug + `","revision_sha":"chap_sha_1","content_markdown":"# Chapter\n\nExisting content."}`, nil
}

func (b *ontologyTestBook) PatchChapter(_ context.Context, slug, _, _ string) error {
	b.patchedChapters = append(b.patchedChapters, slug)
	return nil
}

func (b *ontologyTestBook) PatchChapterSurgical(_ context.Context, slug, _, _, _, _ string) error {
	b.patchedChapters = append(b.patchedChapters, slug)
	return nil
}

func (b *ontologyTestBook) QueryGraph(_ context.Context, _ map[string]any) (string, error) {
	b.queryCalls++
	if b.queryErr != nil {
		return "", b.queryErr
	}
	return b.graphJSON, nil
}

func (b *ontologyTestBook) UpdateOntology(_ context.Context, args map[string]any) (string, error) {
	b.updateCalls++
	b.lastUpdateArgs = args
	if b.updateErr != nil {
		return "", b.updateErr
	}
	return `{"commit_sha":"ont_sha_2","entity_count":2,"relation_count":1}`, nil
}

type staticOntologyCompiler struct {
	res CompilationResult
}

func (c staticOntologyCompiler) CompileKnowledge(_ context.Context, _ CompileKnowledgeRequest) (CompilationResult, error) {
	return c.res, nil
}

func newOntologyTestOrchestrator(t *testing.T, book ghostbook.BookClient, comp KnowledgeCompiler) *Orchestrator {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	wl := &config.Whitelist{
		GhostbookURL:        "https://book.example.com",
		AutoPatchMasterBook: true,
	}
	return &Orchestrator{
		log:      slog.Default(),
		store:    st,
		wl:       wl,
		book:     book,
		gate:     HeuristicGate{},
		compiler: comp,
	}
}

func TestCompileAndApply_SyncsOntologyWithDeduplication(t *testing.T) {
	book := &ontologyTestBook{
		chapters: map[string]string{
			"ONTOLOGY": `{"slug":"ONTOLOGY","revision_sha":"ont_rev_42","content_markdown":"{}"}`,
		},
		graphJSON: `{"nodes":[{"id":"entity:acme","type":"organization","name":"Acme Corp","aliases":["Acme"]}],"edges":[]}`,
	}
	comp := staticOntologyCompiler{
		res: CompilationResult{
			BookPatches: []ChapterPatchProposal{
				{
					Chapter:  "01-team",
					Risk:     "low",
					Citation: "meeting sync",
					NewText:  "### Team Update\n\nAlice Smith joined Acme Corp.",
					Summary:  "Record Alice Smith joining Acme Corp",
				},
			},
			OntologyUpdates: &OntologyUpdateProposal{
				EntityTypes:   []string{"person", "Organization", "person"},
				RelationTypes: []string{"works_at"},
				Entities: []ghostbook.OntologyEntity{
					// Duplicate by alias ("Acme") with no new info -> should be skipped, relations remapped to "acme".
					{ID: "acme-corp", Type: "organization", Name: "Acme", Aliases: []string{"Acme Corp"}},
					// New entity -> should be upserted with default primary_chapter_slug "01-team".
					{ID: "alice-smith", Type: "person", Name: "Alice Smith", Aliases: []string{"Alice", "alice"}},
				},
				Relations: []ghostbook.OntologyRelation{
					{From: "alice-smith", Type: "works_at", To: "acme-corp", Note: "Joined engineering"},
					// Duplicate relation -> should be deduplicated.
					{From: "alice-smith", Type: "works_at", To: "acme", Note: "Duplicate"},
				},
			},
		},
	}

	o := newOntologyTestOrchestrator(t, book, comp)
	sum, err := o.CompileAndApply(context.Background(), "meeting_transcript", "m-1", 1, "Acme Sync", "Alice Smith joined Acme Corp.")
	if err != nil {
		t.Fatalf("CompileAndApply failed: %v", err)
	}
	if sum.AutoPatched != 1 || !sum.OntologyUpdated {
		t.Fatalf("expected AutoPatched=1 and OntologyUpdated=true, got %+v", sum)
	}
	if book.queryCalls != 1 || book.updateCalls != 1 {
		t.Fatalf("expected 1 query_graph and 1 update_ontology call, got query=%d update=%d", book.queryCalls, book.updateCalls)
	}
	if got := book.lastUpdateArgs["expected_revision_sha"]; got != "ont_rev_42" {
		t.Fatalf("expected expected_revision_sha=ont_rev_42, got %v", got)
	}

	rawEnts, _ := json.Marshal(book.lastUpdateArgs["upsert_entities"])
	var ents []ghostbook.OntologyEntity
	_ = json.Unmarshal(rawEnts, &ents)
	if len(ents) != 1 || ents[0].ID != "alice-smith" || ents[0].PrimaryChapterSlug != "01-team" || len(ents[0].Aliases) != 1 {
		t.Fatalf("expected only deduplicated alice-smith entity, got %+v", ents)
	}

	rawRels, _ := json.Marshal(book.lastUpdateArgs["upsert_relations"])
	var rels []ghostbook.OntologyRelation
	_ = json.Unmarshal(rawRels, &rels)
	if len(rels) != 1 || rels[0].From != "alice-smith" || rels[0].To != "acme" || rels[0].SourceSlug != "01-team" {
		t.Fatalf("expected 1 remapped relation to canonical acme, got %+v", rels)
	}
}

func TestCompileAndApply_OntologyDegradesSafelyOnErrors(t *testing.T) {
	t.Run("query_graph unsupported", func(t *testing.T) {
		book := &ontologyTestBook{queryErr: errors.New("tool query_graph not found")}
		comp := staticOntologyCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{Chapter: "01-team", Risk: "low", NewText: "### Update\n\nAlice Smith leads platform.", Summary: "Platform lead"},
				},
				OntologyUpdates: &OntologyUpdateProposal{
					Entities: []ghostbook.OntologyEntity{{ID: "alice-smith", Type: "person", Name: "Alice Smith"}},
				},
			},
		}
		o := newOntologyTestOrchestrator(t, book, comp)
		sum, err := o.CompileAndApply(context.Background(), "meeting_transcript", "m-2", 1, "Sync", "Alice Smith leads platform.")
		if err != nil {
			t.Fatalf("expected chapter compilation to succeed when query_graph fails, got err=%v", err)
		}
		if sum.AutoPatched != 1 || sum.OntologyUpdated || book.updateCalls != 0 {
			t.Fatalf("expected safe degradation without update_ontology call, got sum=%+v updateCalls=%d", sum, book.updateCalls)
		}
	})

	t.Run("update_ontology fails", func(t *testing.T) {
		book := &ontologyTestBook{
			graphJSON: `{"nodes":[],"edges":[]}`,
			updateErr: errors.New("revision conflict"),
		}
		comp := staticOntologyCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{Chapter: "01-team", Risk: "low", NewText: "### Update\n\nBob Jones joined Acme.", Summary: "New hire"},
				},
				OntologyUpdates: &OntologyUpdateProposal{
					Entities: []ghostbook.OntologyEntity{{ID: "bob-jones", Type: "person", Name: "Bob Jones"}},
				},
			},
		}
		o := newOntologyTestOrchestrator(t, book, comp)
		sum, err := o.CompileAndApply(context.Background(), "meeting_transcript", "m-3", 1, "Sync", "Bob Jones joined Acme.")
		if err != nil {
			t.Fatalf("expected chapter compilation to succeed when update_ontology fails, got err=%v", err)
		}
		if sum.AutoPatched != 1 || sum.OntologyUpdated || book.updateCalls != 1 {
			t.Fatalf("expected safe degradation after failed update_ontology, got sum=%+v updateCalls=%d", sum, book.updateCalls)
		}
	})
}
