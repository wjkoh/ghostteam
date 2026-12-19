package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/wjkoh/ghostteam/internal/config"
	"github.com/wjkoh/ghostteam/internal/ghostbook"
	"github.com/wjkoh/ghostteam/internal/store"
)

type ontologyTestBook struct {
	chapters        map[string]string
	patchedChapters []string
	graph           ghostbook.GraphQueryResponse
	queryErr        error
	updateErr       error
	queryCalls      int
	updateCalls     int
	lastUpdateReq   ghostbook.OntologyUpdateRequest
	callOrder       []string
}

func (b *ontologyTestBook) Search(_ context.Context, _ string) (string, error) {
	return `{"matches":[]}`, nil
}

func (b *ontologyTestBook) TableOfContents(_ context.Context) (string, error) {
	return `{"chapters":[{"slug":"01-team","title":"Team"}]}`, nil
}

func (b *ontologyTestBook) ReadChapter(_ context.Context, slug string) (string, error) {
	if slug == "ONTOLOGY" {
		b.callOrder = append(b.callOrder, "read_ontology")
	}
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

func (b *ontologyTestBook) QueryGraphTyped(_ context.Context, _ ghostbook.GraphQueryRequest) (ghostbook.GraphQueryResponse, error) {
	b.callOrder = append(b.callOrder, "query_graph")
	b.queryCalls++
	if b.queryErr != nil {
		return ghostbook.GraphQueryResponse{}, b.queryErr
	}
	return b.graph, nil
}

func (b *ontologyTestBook) UpdateOntologyTyped(_ context.Context, req ghostbook.OntologyUpdateRequest) (ghostbook.OntologyUpdateResponse, error) {
	b.callOrder = append(b.callOrder, "update_ontology")
	b.updateCalls++
	b.lastUpdateReq = req
	if b.updateErr != nil {
		return ghostbook.OntologyUpdateResponse{}, b.updateErr
	}
	return ghostbook.OntologyUpdateResponse{CommitSHA: "ont_sha_2", EntityCount: len(req.Entities), RelationCount: len(req.Relations)}, nil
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
		graph: ghostbook.GraphQueryResponse{
			Nodes: []ghostbook.GraphNode{
				{ID: "entity:acme", Kind: "entity", Type: "organization", Name: "Acme Corp", Aliases: []string{"Acme"}},
			},
		},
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
	wantOrder := []string{"read_ontology", "query_graph", "update_ontology"}
	if !reflect.DeepEqual(book.callOrder, wantOrder) {
		t.Fatalf("expected call order %v, got %v", wantOrder, book.callOrder)
	}

	req := book.lastUpdateReq
	if req.ExpectedRevisionSHA != "ont_rev_42" {
		t.Fatalf("expected expected_revision_sha=ont_rev_42, got %q", req.ExpectedRevisionSHA)
	}
	if !reflect.DeepEqual(req.EntityTypes, []string{"person"}) {
		t.Fatalf("expected existing 'organization' type filtered out leaving [person], got %v", req.EntityTypes)
	}
	if !reflect.DeepEqual(req.RelationTypes, []string{"works_at"}) {
		t.Fatalf("expected relation types [works_at], got %v", req.RelationTypes)
	}
	if len(req.Entities) != 1 || req.Entities[0].ID != "alice-smith" || req.Entities[0].PrimaryChapterSlug != "01-team" || len(req.Entities[0].Aliases) != 1 {
		t.Fatalf("expected only deduplicated alice-smith entity, got %+v", req.Entities)
	}
	if len(req.Relations) != 1 || req.Relations[0].From != "alice-smith" || req.Relations[0].To != "acme" || req.Relations[0].SourceSlug != "01-team" {
		t.Fatalf("expected 1 remapped relation to canonical acme, got %+v", req.Relations)
	}
}

func TestBuildDeduplicatedOntologyUpdate_EdgeCases(t *testing.T) {
	t.Run("same-batch alias collision preserves fields and remaps relations", func(t *testing.T) {
		req, skipped := buildDeduplicatedOntologyUpdate(
			ghostbook.GraphQueryResponse{},
			&OntologyUpdateProposal{
				Entities: []ghostbook.OntologyEntity{
					{ID: "alice-smith", Type: "person", Name: "Alice Smith", Aliases: []string{"Alice"}, Summary: "Staff engineer"},
					{ID: "alice-alias", Type: "person", Name: "Alice", Aliases: []string{"A. Smith"}},
				},
				Relations: []ghostbook.OntologyRelation{
					{From: "alice-alias", Type: "leads", To: "platform-team"},
				},
			},
			[]string{"01-team"},
			CompileMeta{Title: "Batch Alias Sync"},
		)
		if len(skipped) != 0 {
			t.Fatalf("expected no skipped orphans, got %v", skipped)
		}
		if len(req.Entities) != 1 {
			t.Fatalf("expected 1 merged entity, got %+v", req.Entities)
		}
		got := req.Entities[0]
		if got.ID != "alice-smith" || got.Name != "Alice Smith" || got.Type != "person" || got.Summary != "Staff engineer" || got.PrimaryChapterSlug != "01-team" {
			t.Fatalf("same-batch alias merge clobbered entity fields: %+v", got)
		}
		if !reflect.DeepEqual(got.Aliases, []string{"Alice", "A. Smith"}) {
			t.Fatalf("expected merged aliases [Alice A. Smith], got %v", got.Aliases)
		}
		if len(req.Relations) != 1 || req.Relations[0].From != "alice-smith" {
			t.Fatalf("expected relation remapped to alice-smith, got %+v", req.Relations)
		}
	})

	t.Run("repeated matches on existing node accumulate aliases without clobbering", func(t *testing.T) {
		existing := ghostbook.GraphQueryResponse{
			Nodes: []ghostbook.GraphNode{
				{ID: "entity:acme", Kind: "entity", Type: "organization", Name: "Acme Corp", Aliases: []string{"Acme"}, Summary: "Core partner"},
			},
		}
		req, skipped := buildDeduplicatedOntologyUpdate(
			existing,
			&OntologyUpdateProposal{
				Entities: []ghostbook.OntologyEntity{
					{ID: "acme-1", Type: "organization", Name: "Acme", Aliases: []string{"Acme Inc"}},
					{ID: "acme-2", Type: "organization", Name: "Acme Inc", Aliases: []string{"Acme LLC"}},
				},
			},
			[]string{"01-team"},
			CompileMeta{Title: "Repeated Match"},
		)
		if len(skipped) != 0 {
			t.Fatalf("expected no skipped orphans for existing entity updates, got %v", skipped)
		}
		if len(req.Entities) != 1 {
			t.Fatalf("expected 1 merged entity update, got %+v", req.Entities)
		}
		got := req.Entities[0]
		if got.ID != "acme" || got.Name != "Acme Corp" || got.Summary != "Core partner" {
			t.Fatalf("repeated existing match clobbered entity metadata: %+v", got)
		}
		if !reflect.DeepEqual(got.Aliases, []string{"Acme", "Acme Inc", "Acme LLC"}) {
			t.Fatalf("expected accumulated aliases [Acme Acme Inc Acme LLC], got %v", got.Aliases)
		}
	})

	t.Run("chapter node name collision does not hijack entity upsert", func(t *testing.T) {
		existing := ghostbook.GraphQueryResponse{
			Nodes: []ghostbook.GraphNode{
				{ID: "chapter:01-platform", Kind: "chapter", Name: "Platform", Slug: "01-platform"},
				{ID: "chapter:02-ops", Name: "Operations"},
			},
		}
		req, skipped := buildDeduplicatedOntologyUpdate(
			existing,
			&OntologyUpdateProposal{
				Entities: []ghostbook.OntologyEntity{
					{ID: "platform", Type: "system", Name: "Platform", Summary: "Core service"},
					{ID: "operations", Type: "team", Name: "Operations"},
				},
				Relations: []ghostbook.OntologyRelation{
					{From: "operations", Type: "owns", To: "platform"},
				},
			},
			[]string{"01-platform"},
			CompileMeta{Title: "Chapter Collision"},
		)
		if len(skipped) != 0 {
			t.Fatalf("expected no skipped orphans, got %v", skipped)
		}
		if len(req.Entities) != 2 {
			t.Fatalf("expected 2 new entities unaffected by chapter nodes, got %+v", req.Entities)
		}
		if req.Entities[0].ID != "platform" || req.Entities[1].ID != "operations" {
			t.Fatalf("unexpected entity IDs after chapter collision: %+v", req.Entities)
		}
	})

	t.Run("duplicate-only proposal with existing types emits no-op", func(t *testing.T) {
		book := &ontologyTestBook{
			graph: ghostbook.GraphQueryResponse{
				Nodes: []ghostbook.GraphNode{
					{ID: "entity:acme", Kind: "entity", Type: "organization", Name: "Acme Corp", Aliases: []string{"Acme"}},
				},
				Edges: []ghostbook.GraphEdge{
					{From: "entity:alice", Type: "works_at", To: "entity:acme"},
				},
			},
		}
		comp := staticOntologyCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{Chapter: "01-team", Risk: "low", NewText: "### Update\n\nAcme Corp note.", Summary: "Note"},
				},
				OntologyUpdates: &OntologyUpdateProposal{
					EntityTypes:   []string{"organization"},
					RelationTypes: []string{"works_at"},
					Entities:      []ghostbook.OntologyEntity{{ID: "acme", Type: "organization", Name: "Acme Corp"}},
					Relations:     []ghostbook.OntologyRelation{{From: "alice", Type: "works_at", To: "acme"}},
				},
			},
		}
		o := newOntologyTestOrchestrator(t, book, comp)
		sum, err := o.CompileAndApply(context.Background(), "meeting_transcript", "m-dup", 1, "Dup Sync", "Acme Corp note.")
		if err != nil {
			t.Fatalf("CompileAndApply failed: %v", err)
		}
		if sum.OntologyUpdated || book.updateCalls != 0 {
			t.Fatalf("expected no-op without update_ontology call, got sum=%+v updateCalls=%d", sum, book.updateCalls)
		}
	})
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
			graph:     ghostbook.GraphQueryResponse{},
			updateErr: errors.New("revision conflict"),
		}
		comp := staticOntologyCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{Chapter: "01-team", Risk: "low", NewText: "### Update\n\nBob Jones joined Acme.", Summary: "New hire"},
				},
				OntologyUpdates: &OntologyUpdateProposal{
					Entities: []ghostbook.OntologyEntity{{ID: "bob-jones", Type: "person", Name: "Bob Jones"}},
					Relations: []ghostbook.OntologyRelation{
						{From: "bob-jones", Type: "works_at", To: "acme"},
					},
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

func TestBuildDeduplicatedOntologyUpdate_NoOrphanEntityRule(t *testing.T) {
	t.Run("filters orphan new entities while preserving connected new entities, existing updates, and valid relations", func(t *testing.T) {
		existing := ghostbook.GraphQueryResponse{
			Nodes: []ghostbook.GraphNode{
				{ID: "entity:acme", Kind: "entity", Type: "organization", Name: "Acme Corp", Aliases: []string{"Acme"}},
			},
			Edges: []ghostbook.GraphEdge{
				{From: "entity:legacy-service", Type: "depends_on", To: "entity:acme"},
			},
		}
		req, skipped := buildDeduplicatedOntologyUpdate(
			existing,
			&OntologyUpdateProposal{
				Entities: []ghostbook.OntologyEntity{
					// Existing entity update (no new relation needed).
					{ID: "acme", Type: "organization", Name: "Acme Corp", Aliases: []string{"Acme Global"}},
					// Connected new entity via batch relation.
					{ID: "alice-smith", Type: "person", Name: "Alice Smith · Engineering", Aliases: []string{"Alice — Lead"}},
					// New entity already referenced in existing ontology edges.
					{ID: "legacy-service", Type: "system", Name: "Legacy — Service"},
					// Orphan new entity with zero semantic relations -> must be filtered out.
					{ID: "floating-widget", Type: "system", Name: "Floating Widget"},
					// Orphan new entity with only a chapter link -> must be filtered out.
					{ID: "chapter-only-node", Type: "concept", Name: "Chapter Only Node"},
				},
				Relations: []ghostbook.OntologyRelation{
					{From: "alice-smith", Type: "leads", To: "acme"},
					{From: "chapter-only-node", Type: "decided_in", To: "chapter:01-team"},
				},
			},
			[]string{"01-team"},
			CompileMeta{Title: "No Orphan Sync"},
		)

		wantSkipped := []string{"floating-widget", "chapter-only-node"}
		if !reflect.DeepEqual(skipped, wantSkipped) {
			t.Fatalf("expected skipped orphans %v, got %v", wantSkipped, skipped)
		}
		if len(req.Entities) != 3 {
			t.Fatalf("expected 3 committed entities (acme, alice-smith, legacy-service), got %+v", req.Entities)
		}
		if req.Entities[0].ID != "acme" || !reflect.DeepEqual(req.Entities[0].Aliases, []string{"Acme", "Acme Global"}) {
			t.Fatalf("expected existing entity acme updated cleanly, got %+v", req.Entities[0])
		}
		if req.Entities[1].ID != "alice-smith" || req.Entities[1].Name != "Alice Smith Engineering" || !reflect.DeepEqual(req.Entities[1].Aliases, []string{"Alice Lead"}) {
			t.Fatalf("expected normalized label and alias for alice-smith, got %+v", req.Entities[1])
		}
		if req.Entities[2].ID != "legacy-service" || req.Entities[2].Name != "Legacy Service" {
			t.Fatalf("expected existing-edge connected entity legacy-service with normalized label, got %+v", req.Entities[2])
		}
		if len(req.Relations) != 1 || req.Relations[0].From != "alice-smith" || req.Relations[0].To != "acme" {
			t.Fatalf("expected only 1 valid relation (alice-smith -> acme), got %+v", req.Relations)
		}
	})

	t.Run("chapter-only orphan proposal skips update_ontology call", func(t *testing.T) {
		book := &ontologyTestBook{
			chapters: map[string]string{
				"ONTOLOGY": `{"slug":"ONTOLOGY","revision_sha":"ont_rev_99","content_markdown":"{}"}`,
			},
			graph: ghostbook.GraphQueryResponse{},
		}
		comp := staticOntologyCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{Chapter: "01-team", Risk: "low", NewText: "### Update\n\nMentioned a chapter-only concept.", Summary: "Note"},
				},
				OntologyUpdates: &OntologyUpdateProposal{
					Entities: []ghostbook.OntologyEntity{
						{ID: "chapter-only-node", Type: "concept", Name: "Chapter Only Node"},
					},
					Relations: []ghostbook.OntologyRelation{
						{From: "chapter-only-node", Type: "decided_in", To: "chapter:01-team"},
					},
				},
			},
		}
		o := newOntologyTestOrchestrator(t, book, comp)
		sum, err := o.CompileAndApply(context.Background(), "meeting_transcript", "m-chapter-orphan", 1, "Chapter Orphan Sync", "Mentioned a chapter-only concept.")
		if err != nil {
			t.Fatalf("CompileAndApply failed: %v", err)
		}
		if sum.AutoPatched != 1 || sum.OntologyUpdated || book.updateCalls != 0 {
			t.Fatalf("expected chapter-only orphan proposal to skip update_ontology, got sum=%+v updateCalls=%d", sum, book.updateCalls)
		}
	})

	t.Run("deduplicates against pre-existing node names and aliases containing middots or em dashes", func(t *testing.T) {
		existing := ghostbook.GraphQueryResponse{
			Nodes: []ghostbook.GraphNode{
				{
					ID:      "entity:alice-smith",
					Kind:    "entity",
					Type:    "person",
					Name:    "Alice Smith · Engineering",
					Aliases: []string{"Alice — Lead"},
				},
				{
					ID:   "entity:acme",
					Kind: "entity",
					Type: "organization",
					Name: "Acme Corp",
				},
			},
		}
		req, skipped := buildDeduplicatedOntologyUpdate(
			existing,
			&OntologyUpdateProposal{
				Entities: []ghostbook.OntologyEntity{
					{ID: "alice-dup-name", Type: "person", Name: "Alice Smith · Engineering", Summary: "Leads platform"},
					{ID: "alice-dup-alias", Type: "person", Name: "Alice S", Aliases: []string{"Alice — Lead"}},
				},
				Relations: []ghostbook.OntologyRelation{
					{From: "alice-dup-name", Type: "works_at", To: "acme"},
				},
			},
			[]string{"01-team"},
			CompileMeta{Title: "Dedup Punctuation Sync"},
		)
		if len(skipped) != 0 {
			t.Fatalf("expected zero skipped orphans, got %v", skipped)
		}
		if len(req.Entities) != 1 || req.Entities[0].ID != "alice-smith" {
			t.Fatalf("expected both proposals to deduplicate into existing alice-smith, got %+v", req.Entities)
		}
		if len(req.Relations) != 1 || req.Relations[0].From != "alice-smith" || req.Relations[0].To != "acme" {
			t.Fatalf("expected remapped relation alice-smith -> acme, got %+v", req.Relations)
		}
	})

	t.Run("orphan-only proposal skips update_ontology call", func(t *testing.T) {
		book := &ontologyTestBook{
			chapters: map[string]string{
				"ONTOLOGY": `{"slug":"ONTOLOGY","revision_sha":"ont_rev_99","content_markdown":"{}"}`,
			},
			graph: ghostbook.GraphQueryResponse{},
		}
		comp := staticOntologyCompiler{
			res: CompilationResult{
				BookPatches: []ChapterPatchProposal{
					{Chapter: "01-team", Risk: "low", NewText: "### Update\n\nMentioned a standalone concept.", Summary: "Note"},
				},
				OntologyUpdates: &OntologyUpdateProposal{
					Entities: []ghostbook.OntologyEntity{
						{ID: "orphan-concept", Type: "concept", Name: "Orphan · Concept — Test"},
					},
				},
			},
		}
		o := newOntologyTestOrchestrator(t, book, comp)
		sum, err := o.CompileAndApply(context.Background(), "meeting_transcript", "m-orphan", 1, "Orphan Sync", "Mentioned a standalone concept.")
		if err != nil {
			t.Fatalf("CompileAndApply failed: %v", err)
		}
		if sum.AutoPatched != 1 || sum.OntologyUpdated || book.updateCalls != 0 {
			t.Fatalf("expected orphan-only proposal to skip update_ontology, got sum=%+v updateCalls=%d", sum, book.updateCalls)
		}
	})
}
