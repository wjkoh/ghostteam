package ghostbook

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// OntologyEntity represents a canonical entity in GhostBook's src/ONTOLOGY.json.
type OntologyEntity struct {
	ID                 string   `json:"id"`
	Type               string   `json:"type"`
	Name               string   `json:"name"`
	Aliases            []string `json:"aliases,omitempty"`
	Summary            string   `json:"summary,omitempty"`
	PrimaryChapterSlug string   `json:"primary_chapter_slug,omitempty"`
}

// OntologyRelation represents a directed typed relation in GhostBook's src/ONTOLOGY.json.
type OntologyRelation struct {
	From       string `json:"from"`
	Type       string `json:"type"`
	To         string `json:"to"`
	SourceSlug string `json:"source_slug,omitempty"`
	Note       string `json:"note,omitempty"`
}

// GraphQueryRequest models arguments for GhostBook's query_graph MCP tool.
type GraphQueryRequest struct {
	Query        string `json:"query,omitempty"`
	NodeID       string `json:"node_id,omitempty"`
	EntityType   string `json:"entity_type,omitempty"`
	RelationType string `json:"relation_type,omitempty"`
	Depth        int    `json:"depth,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

// ToArgs converts a GraphQueryRequest into MCP tool arguments.
func (r GraphQueryRequest) ToArgs() map[string]any {
	args := make(map[string]any)
	if v := strings.TrimSpace(r.Query); v != "" {
		args["query"] = v
	}
	if v := strings.TrimSpace(r.NodeID); v != "" {
		args["node_id"] = v
	}
	if v := strings.TrimSpace(r.EntityType); v != "" {
		args["entity_type"] = v
	}
	if v := strings.TrimSpace(r.RelationType); v != "" {
		args["relation_type"] = v
	}
	if r.Depth > 0 {
		args["depth"] = r.Depth
	}
	if r.Limit > 0 {
		args["limit"] = r.Limit
	}
	return args
}

// GraphNode represents a node returned by GhostBook's query_graph MCP tool.
type GraphNode struct {
	ID                 string   `json:"id"`
	Kind               string   `json:"kind,omitempty"`
	Type               string   `json:"type,omitempty"`
	Name               string   `json:"name,omitempty"`
	Aliases            []string `json:"aliases,omitempty"`
	Summary            string   `json:"summary,omitempty"`
	PrimaryChapterSlug string   `json:"primary_chapter_slug,omitempty"`
	Slug               string   `json:"slug,omitempty"`
}

// GraphEdge represents a directed edge returned by GhostBook's query_graph MCP tool.
type GraphEdge struct {
	From       string `json:"from"`
	Type       string `json:"type"`
	To         string `json:"to"`
	SourceSlug string `json:"source_slug,omitempty"`
	Note       string `json:"note,omitempty"`
}

// GraphQueryResponse models the JSON response from GhostBook's query_graph MCP tool.
type GraphQueryResponse struct {
	Nodes      []GraphNode `json:"nodes,omitempty"`
	Edges      []GraphEdge `json:"edges,omitempty"`
	TotalNodes int         `json:"total_nodes,omitempty"`
	TotalEdges int         `json:"total_edges,omitempty"`
}

// OntologyUpdateRequest models arguments for GhostBook's update_ontology MCP tool.
type OntologyUpdateRequest struct {
	ExpectedRevisionSHA string             `json:"expected_revision_sha,omitempty"`
	EntityTypes         []string           `json:"add_entity_types,omitempty"`
	RelationTypes       []string           `json:"add_relation_types,omitempty"`
	Entities            []OntologyEntity   `json:"upsert_entities,omitempty"`
	Relations           []OntologyRelation `json:"upsert_relations,omitempty"`
	CommitMessage       string             `json:"commit_message"`
	AuthorName          string             `json:"author_name,omitempty"`
}

// ToArgs converts an OntologyUpdateRequest into MCP tool arguments matching GhostBook's update_ontology schema.
func (r OntologyUpdateRequest) ToArgs() map[string]any {
	args := map[string]any{
		"commit_message": strings.TrimSpace(r.CommitMessage),
	}
	if v := strings.TrimSpace(r.ExpectedRevisionSHA); v != "" {
		args["expected_revision_sha"] = v
	}
	if len(r.EntityTypes) > 0 {
		args["add_entity_types"] = r.EntityTypes
	}
	if len(r.RelationTypes) > 0 {
		args["add_relation_types"] = r.RelationTypes
	}
	if len(r.Entities) > 0 {
		args["upsert_entities"] = r.Entities
	}
	if len(r.Relations) > 0 {
		args["upsert_relations"] = r.Relations
	}
	if v := strings.TrimSpace(r.AuthorName); v != "" {
		args["author_name"] = v
	}
	return args
}

// OntologyUpdateResponse models the JSON response from GhostBook's update_ontology MCP tool.
type OntologyUpdateResponse struct {
	CommitSHA     string `json:"commit_sha,omitempty"`
	RevisionSHA   string `json:"revision_sha,omitempty"`
	EntityCount   int    `json:"entity_count,omitempty"`
	RelationCount int    `json:"relation_count,omitempty"`
}

// QueryGraphTyped queries GhostBook's derived knowledge graph and unmarshals the typed response.
func (c *Client) QueryGraphTyped(ctx context.Context, req GraphQueryRequest) (GraphQueryResponse, error) {
	raw, err := c.QueryGraph(ctx, req.ToArgs())
	if err != nil {
		return GraphQueryResponse{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return GraphQueryResponse{}, nil
	}
	var resp GraphQueryResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return GraphQueryResponse{}, fmt.Errorf("ghostbook parse query_graph: %w", err)
	}
	return resp, nil
}

// UpdateOntologyTyped applies an optimistic-locked mutation to src/ONTOLOGY.json and unmarshals the typed response.
func (c *Client) UpdateOntologyTyped(ctx context.Context, req OntologyUpdateRequest) (OntologyUpdateResponse, error) {
	raw, err := c.UpdateOntology(ctx, req.ToArgs())
	if err != nil {
		return OntologyUpdateResponse{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return OntologyUpdateResponse{}, nil
	}
	var resp OntologyUpdateResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return OntologyUpdateResponse{}, fmt.Errorf("ghostbook parse update_ontology: %w", err)
	}
	return resp, nil
}
