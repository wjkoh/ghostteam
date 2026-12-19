package config

import "strings"

// AgentRole identifies a specialist execution identity for least-privilege credentials and audit attribution.
type AgentRole string

const (
	RoleScout       AgentRole = "scout"
	RoleCompiler    AgentRole = "compiler"
	RoleBuilder     AgentRole = "builder"
	RoleCoordinator AgentRole = "coordinator"
)

// AgentRoleIdentity describes a specialist agent identity, its access mode, and its optional credential env var.
type AgentRoleIdentity struct {
	Role        AgentRole `json:"role"`
	DisplayName string    `json:"display_name"`
	ReadOnly    bool      `json:"read_only"`
	EnvTokenVar string    `json:"env_token_var,omitempty"`
}

// DefaultRoleRegistry returns the canonical specialist role registry for GhostTeam.
func DefaultRoleRegistry() map[AgentRole]AgentRoleIdentity {
	return map[AgentRole]AgentRoleIdentity{
		RoleScout: {
			Role:        RoleScout,
			DisplayName: "GhostTeam Scout",
			ReadOnly:    true,
			EnvTokenVar: "GHOSTBOOK_SCOUT_TOKEN",
		},
		RoleCompiler: {
			Role:        RoleCompiler,
			DisplayName: "GhostTeam Compiler",
			ReadOnly:    false,
			EnvTokenVar: "GHOSTBOOK_COMPILER_TOKEN",
		},
		RoleBuilder: {
			Role:        RoleBuilder,
			DisplayName: "GhostTeam Builder",
			ReadOnly:    false,
		},
		RoleCoordinator: {
			Role:        RoleCoordinator,
			DisplayName: "GhostTeam Coordinator",
			ReadOnly:    false,
		},
	}
}

// ResolveGhostBookToken resolves an optional role-specific GhostBook bearer token
// (GHOSTBOOK_SCOUT_TOKEN or GHOSTBOOK_COMPILER_TOKEN), falling back cleanly to GHOSTBOOK_BEARER_TOKEN.
func ResolveGhostBookToken(role AgentRole) string {
	switch role {
	case RoleScout:
		if tok := strings.TrimSpace(SecretEnv("GHOSTBOOK_SCOUT_TOKEN")); tok != "" {
			return tok
		}
	case RoleCompiler:
		if tok := strings.TrimSpace(SecretEnv("GHOSTBOOK_COMPILER_TOKEN")); tok != "" {
			return tok
		}
	}
	return strings.TrimSpace(SecretEnv("GHOSTBOOK_BEARER_TOKEN"))
}
