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
	book := o.bookForCompiler()
	if proposal == nil || book == nil || len(updatedChapters) == 0 {
		return false
	}
	if len(proposal.EntityTypes) == 0 && len(proposal.RelationTypes) == 0 &&
		len(proposal.Entities) == 0 && len(proposal.Relations) == 0 {
		return false
	}
	oc, ok := book.(OntologyBookClient)
	if !ok {
		return false
	}

	syncCtx, cancel := context.WithTimeout(ctx, compilerMutationTimeout)
	defer cancel()

	// Read ONTOLOGY revision SHA before querying the graph so optimistic concurrency
	// catches any concurrent ontology mutation between read and write.
	var expectedRev string
	if rawOnt, rErr := book.ReadChapter(syncCtx, "ONTOLOGY"); rErr == nil {
		expectedRev = extractRevisionSHA(rawOnt)
	}

	graph, err := oc.QueryGraphTyped(syncCtx, ghostbook.GraphQueryRequest{Limit: 200})
	if err != nil {
		o.log.Warn("compiler ontology query_graph failed; skipping ontology sync", "err", err)
		return false
	}

	req, skippedOrphans := buildDeduplicatedOntologyUpdate(graph, proposal, updatedChapters, meta)
	if len(skippedOrphans) > 0 {
		o.log.Info("compiler ontology skipped orphan entities without semantic relations", "count", len(skippedOrphans), "entity_ids", skippedOrphans)
	}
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

func normalizeOntologyLabel(raw string) string {
	s := strings.NewReplacer("·", " ", "—", " ").Replace(raw)
	return strings.Join(strings.Fields(s), " ")
}

func isChapterEndpoint(endpoint string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(endpoint)), "chapter:")
}

func buildDeduplicatedOntologyUpdate(
	existing ghostbook.GraphQueryResponse,
	proposal *OntologyUpdateProposal,
	updatedChapters []string,
	meta CompileMeta,
) (ghostbook.OntologyUpdateRequest, []string) {
	defaultSlug := ""
	if len(updatedChapters) > 0 {
		defaultSlug = strings.TrimSpace(updatedChapters[0])
	}

	existingByID := make(map[string]ghostbook.GraphNode, len(existing.Nodes))
	preExistingIDs := make(map[string]struct{}, len(existing.Nodes))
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
		preExistingIDs[cid] = struct{}{}
		if t := strings.ToLower(strings.TrimSpace(n.Type)); t != "" {
			existingEntityTypes[t] = struct{}{}
		}
		if nameKey := strings.ToLower(strings.TrimSpace(n.Name)); nameKey != "" {
			existingAliasToID[nameKey] = cid
		}
		if normName := strings.ToLower(normalizeOntologyLabel(n.Name)); normName != "" {
			existingAliasToID[normName] = cid
		}
		for _, a := range n.Aliases {
			if aKey := strings.ToLower(strings.TrimSpace(a)); aKey != "" {
				existingAliasToID[aKey] = cid
			}
			if normAlias := strings.ToLower(normalizeOntologyLabel(a)); normAlias != "" {
				existingAliasToID[normAlias] = cid
			}
		}
	}

	existingEdges := make(map[string]struct{}, len(existing.Edges))
	existingRelationTypes := make(map[string]struct{}, len(existing.Edges))
	connectedIDs := make(map[string]struct{}, len(existing.Edges)*2)
	for _, e := range existing.Edges {
		if t := strings.ToLower(strings.TrimSpace(e.Type)); t != "" {
			existingRelationTypes[t] = struct{}{}
		}
		key := ontologyEdgeKey(e.From, e.Type, e.To)
		if key != "" {
			existingEdges[key] = struct{}{}
		}
		from := remapOntologyEndpoint(e.From, nil)
		to := remapOntologyEndpoint(e.To, nil)
		if from != "" && to != "" && from != to && !isChapterEndpoint(from) && !isChapterEndpoint(to) {
			connectedIDs[from] = struct{}{}
			connectedIDs[to] = struct{}{}
		}
	}

	entityTypes := filterNewLowerStrings(proposal.EntityTypes, existingEntityTypes)
	relationTypes := filterNewLowerStrings(proposal.RelationTypes, existingRelationTypes)

	idRemap := make(map[string]string)
	batchByID := make(map[string]int)
	var entities []ghostbook.OntologyEntity

	for _, ent := range proposal.Entities {
		cid := normalizeOntologyID(ent.ID)
		name := normalizeOntologyLabel(ent.Name)
		entType := strings.ToLower(strings.TrimSpace(ent.Type))
		if cid == "" && name != "" {
			cid = normalizeChapterSlug(name)
		}
		if cid == "" || name == "" || entType == "" {
			continue
		}
		normalizedAliases := make([]string, 0, len(ent.Aliases))
		for _, a := range ent.Aliases {
			if cleanAlias := normalizeOntologyLabel(a); cleanAlias != "" {
				normalizedAliases = append(normalizedAliases, cleanAlias)
			}
		}

		// Resolve against existing graph nodes and earlier batch entities by ID, name, or alias.
		matchedID := ""
		if _, ok := existingByID[cid]; ok {
			matchedID = cid
		} else if existingID, ok := existingAliasToID[strings.ToLower(name)]; ok {
			matchedID = existingID
		} else {
			for _, a := range normalizedAliases {
				if existingID, ok := existingAliasToID[strings.ToLower(a)]; ok {
					matchedID = existingID
					break
				}
			}
		}

		if matchedID != "" {
			idRemap[cid] = matchedID
			ex := existingByID[matchedID]
			mergedAliases, addedAlias := mergeOntologyAliases(ex.Name, ex.Aliases, name, normalizedAliases)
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

		cleanAliases, _ := mergeOntologyAliases(name, nil, "", normalizedAliases)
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
		if !isChapterEndpoint(from) && !isChapterEndpoint(to) {
			connectedIDs[from] = struct{}{}
			connectedIDs[to] = struct{}{}
		}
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

	// Enforce no-orphan entity rule: skip newly proposed entities that have zero semantic
	// entity-to-entity relations in this batch or the existing ontology snapshot, while
	// preserving updates to existing entities.
	filteredEntities := make([]ghostbook.OntologyEntity, 0, len(entities))
	var skippedOrphans []string
	skippedSet := make(map[string]struct{})
	for _, ent := range entities {
		if _, isExisting := preExistingIDs[ent.ID]; isExisting {
			filteredEntities = append(filteredEntities, ent)
			continue
		}
		if _, ok := connectedIDs[ent.ID]; ok {
			filteredEntities = append(filteredEntities, ent)
			continue
		}
		skippedOrphans = append(skippedOrphans, ent.ID)
		skippedSet[ent.ID] = struct{}{}
	}

	filteredRelations := relations
	if len(skippedSet) > 0 {
		filteredRelations = make([]ghostbook.OntologyRelation, 0, len(relations))
		for _, rel := range relations {
			if _, dropFrom := skippedSet[rel.From]; dropFrom {
				continue
			}
			if _, dropTo := skippedSet[rel.To]; dropTo {
				continue
			}
			filteredRelations = append(filteredRelations, rel)
		}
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
		Entities:      filteredEntities,
		Relations:     filteredRelations,
		CommitMessage: fmt.Sprintf("ghostteam(compiler): sync ontology for %s", truncateRunes(commitTarget, 64)),
	}, skippedOrphans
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
