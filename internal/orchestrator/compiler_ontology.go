package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/wjkoh/ghostteam/internal/ghostbook"
)

// syncCompilerOntology inspects existing GhostBook knowledge graph nodes via query_graph to prevent
// duplicate IDs or aliases, then applies newly introduced entities, aliases, and directed relations
// to src/ONTOLOGY.json via update_ontology with optimistic concurrency. Any unsupported tool or
// runtime error degrades safely with a warning log without blocking chapter compilation.
func (o *Orchestrator) syncCompilerOntology(
	ctx context.Context,
	meta CompileMeta,
	updatedChapters []string,
	proposal *OntologyUpdateProposal,
) bool {
	if proposal == nil || o.book == nil || len(updatedChapters) == 0 {
		return false
	}
	if len(proposal.EntityTypes) == 0 && len(proposal.RelationTypes) == 0 &&
		len(proposal.Entities) == 0 && len(proposal.Relations) == 0 {
		return false
	}
	oc, ok := o.book.(OntologyBookClient)
	if !ok {
		return false
	}

	syncCtx, cancel := context.WithTimeout(ctx, compilerMutationTimeout)
	defer cancel()

	// Read ONTOLOGY revision SHA before querying the graph so optimistic concurrency
	// catches any concurrent ontology mutation between read and write.
	var expectedRev string
	if rawOnt, rErr := o.book.ReadChapter(syncCtx, "ONTOLOGY"); rErr == nil {
		expectedRev = extractRevisionSHA(rawOnt)
	}

	graph, err := oc.QueryGraphTyped(syncCtx, ghostbook.GraphQueryRequest{Limit: 200})
	if err != nil {
		o.log.Warn("compiler ontology query_graph failed; skipping ontology sync", "err", err)
		return false
	}

	req := buildDeduplicatedOntologyUpdate(graph, proposal, updatedChapters, meta)
	if len(req.EntityTypes) == 0 && len(req.RelationTypes) == 0 &&
		len(req.Entities) == 0 && len(req.Relations) == 0 {
		return false
	}
	req.ExpectedRevisionSHA = expectedRev

	if _, err := oc.UpdateOntologyTyped(syncCtx, req); err != nil {
		o.log.Warn("compiler ontology update_ontology failed; continuing without blocking compilation", "err", err)
		return false
	}
	return true
}

func isChapterGraphNode(n ghostbook.GraphNode) bool {
	return strings.EqualFold(strings.TrimSpace(n.Kind), "chapter") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(n.ID)), "chapter:")
}

func normalizeOntologyID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "entity:")
	return strings.TrimSpace(s)
}

func buildDeduplicatedOntologyUpdate(
	existing ghostbook.GraphQueryResponse,
	proposal *OntologyUpdateProposal,
	updatedChapters []string,
	meta CompileMeta,
) ghostbook.OntologyUpdateRequest {
	defaultSlug := ""
	if len(updatedChapters) > 0 {
		defaultSlug = strings.TrimSpace(updatedChapters[0])
	}

	existingByID := make(map[string]ghostbook.GraphNode, len(existing.Nodes))
	existingAliasToID := make(map[string]string, len(existing.Nodes)*2)
	existingEntityTypes := make(map[string]struct{}, len(existing.Nodes))
	for _, n := range existing.Nodes {
		if isChapterGraphNode(n) {
			continue
		}
		cid := normalizeOntologyID(n.ID)
		if cid == "" {
			continue
		}
		existingByID[cid] = n
		if t := strings.ToLower(strings.TrimSpace(n.Type)); t != "" {
			existingEntityTypes[t] = struct{}{}
		}
		if nameKey := strings.ToLower(strings.TrimSpace(n.Name)); nameKey != "" {
			existingAliasToID[nameKey] = cid
		}
		for _, a := range n.Aliases {
			if aKey := strings.ToLower(strings.TrimSpace(a)); aKey != "" {
				existingAliasToID[aKey] = cid
			}
		}
	}

	existingEdges := make(map[string]struct{}, len(existing.Edges))
	existingRelationTypes := make(map[string]struct{}, len(existing.Edges))
	for _, e := range existing.Edges {
		if t := strings.ToLower(strings.TrimSpace(e.Type)); t != "" {
			existingRelationTypes[t] = struct{}{}
		}
		key := ontologyEdgeKey(e.From, e.Type, e.To)
		if key != "" {
			existingEdges[key] = struct{}{}
		}
	}

	entityTypes := filterNewLowerStrings(proposal.EntityTypes, existingEntityTypes)
	relationTypes := filterNewLowerStrings(proposal.RelationTypes, existingRelationTypes)

	idRemap := make(map[string]string)
	batchByID := make(map[string]int)
	var entities []ghostbook.OntologyEntity

	for _, ent := range proposal.Entities {
		cid := normalizeOntologyID(ent.ID)
		name := strings.TrimSpace(ent.Name)
		entType := strings.ToLower(strings.TrimSpace(ent.Type))
		if cid == "" && name != "" {
			cid = normalizeChapterSlug(name)
		}
		if cid == "" || name == "" || entType == "" {
			continue
		}

		// Resolve against existing graph nodes and earlier batch entities by ID, name, or alias.
		matchedID := ""
		if _, ok := existingByID[cid]; ok {
			matchedID = cid
		} else if existingID, ok := existingAliasToID[strings.ToLower(name)]; ok {
			matchedID = existingID
		} else {
			for _, a := range ent.Aliases {
				if existingID, ok := existingAliasToID[strings.ToLower(strings.TrimSpace(a))]; ok {
					matchedID = existingID
					break
				}
			}
		}

		if matchedID != "" {
			idRemap[cid] = matchedID
			ex := existingByID[matchedID]
			mergedAliases, addedAlias := mergeOntologyAliases(ex.Name, ex.Aliases, name, ent.Aliases)
			summary := strings.TrimSpace(ent.Summary)
			if summary == "" {
				summary = strings.TrimSpace(ex.Summary)
			}
			primarySlug := strings.TrimSpace(ent.PrimaryChapterSlug)
			if primarySlug == "" {
				primarySlug = strings.TrimSpace(ex.PrimaryChapterSlug)
			}
			// Skip pure duplicates that add no new aliases or metadata.
			if !addedAlias &&
				summary == strings.TrimSpace(ex.Summary) &&
				primarySlug == strings.TrimSpace(ex.PrimaryChapterSlug) {
				continue
			}
			updated := ghostbook.OntologyEntity{
				ID:                 matchedID,
				Type:               firstNonEmpty(strings.ToLower(strings.TrimSpace(ex.Type)), entType),
				Name:               firstNonEmpty(strings.TrimSpace(ex.Name), name),
				Aliases:            mergedAliases,
				Summary:            summary,
				PrimaryChapterSlug: primarySlug,
			}
			if idx, dup := batchByID[matchedID]; dup {
				entities[idx] = updated
			} else {
				batchByID[matchedID] = len(entities)
				entities = append(entities, updated)
			}
			existingByID[matchedID] = ghostbook.GraphNode{
				ID:                 updated.ID,
				Kind:               "entity",
				Type:               updated.Type,
				Name:               updated.Name,
				Aliases:            updated.Aliases,
				Summary:            updated.Summary,
				PrimaryChapterSlug: updated.PrimaryChapterSlug,
			}
			for _, a := range mergedAliases {
				existingAliasToID[strings.ToLower(a)] = matchedID
			}
			continue
		}

		cleanAliases, _ := mergeOntologyAliases(name, nil, "", ent.Aliases)
		primarySlug := strings.TrimSpace(ent.PrimaryChapterSlug)
		if primarySlug == "" {
			primarySlug = defaultSlug
		}
		clean := ghostbook.OntologyEntity{
			ID:                 cid,
			Type:               entType,
			Name:               name,
			Aliases:            cleanAliases,
			Summary:            strings.TrimSpace(ent.Summary),
			PrimaryChapterSlug: primarySlug,
		}
		batchByID[cid] = len(entities)
		entities = append(entities, clean)
		existingByID[cid] = ghostbook.GraphNode{
			ID:                 clean.ID,
			Kind:               "entity",
			Type:               clean.Type,
			Name:               clean.Name,
			Aliases:            clean.Aliases,
			Summary:            clean.Summary,
			PrimaryChapterSlug: clean.PrimaryChapterSlug,
		}
		existingAliasToID[strings.ToLower(name)] = cid
		for _, a := range cleanAliases {
			existingAliasToID[strings.ToLower(a)] = cid
		}
	}

	seenNewEdges := make(map[string]struct{}, len(proposal.Relations))
	var relations []ghostbook.OntologyRelation
	for _, rel := range proposal.Relations {
		from := remapOntologyEndpoint(rel.From, idRemap)
		to := remapOntologyEndpoint(rel.To, idRemap)
		relType := strings.ToLower(strings.TrimSpace(rel.Type))
		if from == "" || to == "" || relType == "" || from == to {
			continue
		}
		key := ontologyEdgeKey(from, relType, to)
		if _, exists := existingEdges[key]; exists {
			continue
		}
		if _, dup := seenNewEdges[key]; dup {
			continue
		}
		seenNewEdges[key] = struct{}{}
		sourceSlug := strings.TrimSpace(rel.SourceSlug)
		if sourceSlug == "" {
			sourceSlug = defaultSlug
		}
		relations = append(relations, ghostbook.OntologyRelation{
			From:       from,
			Type:       relType,
			To:         to,
			SourceSlug: sourceSlug,
			Note:       strings.TrimSpace(rel.Note),
		})
	}

	commitTarget := strings.TrimSpace(meta.Title)
	if commitTarget == "" {
		commitTarget = defaultSlug
	}
	if commitTarget == "" {
		commitTarget = "knowledge compilation"
	}

	return ghostbook.OntologyUpdateRequest{
		EntityTypes:   entityTypes,
		RelationTypes: relationTypes,
		Entities:      entities,
		Relations:     relations,
		CommitMessage: fmt.Sprintf("ghostteam(compiler): sync ontology for %s", truncateRunes(commitTarget, 64)),
	}
}

func remapOntologyEndpoint(raw string, remap map[string]string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "chapter:") {
		return "chapter:" + strings.TrimSpace(trimmed[len("chapter:"):])
	}
	norm := normalizeOntologyID(trimmed)
	if mapped, ok := remap[norm]; ok {
		return mapped
	}
	return norm
}

func ontologyEdgeKey(from, relType, to string) string {
	f := remapOntologyEndpoint(from, nil)
	t := remapOntologyEndpoint(to, nil)
	r := strings.ToLower(strings.TrimSpace(relType))
	if f == "" || t == "" || r == "" {
		return ""
	}
	return f + "|" + r + "|" + t
}

func mergeOntologyAliases(canonicalName string, existingAliases []string, proposedName string, proposedAliases []string) ([]string, bool) {
	seen := make(map[string]struct{})
	if k := strings.ToLower(strings.TrimSpace(canonicalName)); k != "" {
		seen[k] = struct{}{}
	}
	var out []string
	for _, a := range existingAliases {
		trimmed := strings.TrimSpace(a)
		k := strings.ToLower(trimmed)
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, trimmed)
	}
	added := false
	addCand := func(cand string) {
		trimmed := strings.TrimSpace(cand)
		k := strings.ToLower(trimmed)
		if k == "" {
			return
		}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, trimmed)
		added = true
	}
	if strings.TrimSpace(proposedName) != "" {
		addCand(proposedName)
	}
	for _, a := range proposedAliases {
		addCand(a)
	}
	return out, added
}

func filterNewLowerStrings(items []string, existing map[string]struct{}) []string {
	seen := make(map[string]struct{}, len(items))
	var out []string
	for _, item := range items {
		v := strings.ToLower(strings.TrimSpace(item))
		if v == "" {
			continue
		}
		if _, exists := existing[v]; exists {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
