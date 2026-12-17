package config

import (
	"path/filepath"
	"testing"
)

func TestLoadExampleWhitelist(t *testing.T) {
	path := filepath.Join("..", "..", "examples", "whitelist.example.json")
	w, err := LoadWhitelist(path)
	if err != nil {
		t.Fatalf("LoadWhitelist(%q) failed: %v", path, err)
	}
	if w.TeamID != "acme-product-pilot" {
		t.Fatalf("unexpected team_id: %q", w.TeamID)
	}
	if !w.IsSilentGroup(-1001000001) {
		t.Fatal("expected group -1001000001 to be silent")
	}
	if w.IsSilentGroup(10001) {
		t.Fatal("did not expect DM id 10001 to be silent group")
	}
	if !w.IsAllowedEmailDomain("alice@example.com") {
		t.Fatal("expected example.com to be allowed")
	}
	if w.IsAllowedEmailDomain("external@other.org") {
		t.Fatal("expected other.org to be rejected")
	}
	if len(w.AdminUsers()) != 1 {
		t.Fatalf("expected 1 admin, got %d", len(w.AdminUsers()))
	}
	if u, ok := w.LookupUser(10001); !ok || u.DisplayName == "" {
		t.Fatalf("LookupUser(10001) failed: %+v %v", u, ok)
	}
	if u, ok := w.LookupEmail("alice@example.com"); !ok || u.TelegramID != 10001 {
		t.Fatalf("LookupEmail failed: %+v %v", u, ok)
	}
	if g, ok := w.LookupSilentGroup(-1001000001); !ok || g.Name == "" {
		t.Fatalf("LookupSilentGroup failed: %+v %v", g, ok)
	}
	w.ApprovalGatedGroups = []GroupChat{{ChatID: -9901, Name: "Working Room", Mode: ModeApprovalGatedPost}}
	if err := w.Validate(); err != nil {
		t.Fatalf("Validate with approval group failed: %v", err)
	}
	if g, ok := w.LookupApprovalGroup(-9901); !ok || g.Name != "Working Room" {
		t.Fatalf("LookupApprovalGroup failed: %+v %v", g, ok)
	}
	if len(w.ApprovalGroups()) != 1 {
		t.Fatalf("ApprovalGroups expected 1, got %d", len(w.ApprovalGroups()))
	}
}

func TestValidateRejectsUnsafeGroupMode(t *testing.T) {
	w := Whitelist{
		TeamID:              "t1",
		BotHandle:           "@bot",
		EmailAddress:        "desk@example.com",
		GhostbookURL:        "https://book.example.com",
		AllowedEmailDomains: []string{"example.com"},
		SilentGroupChats: []SilentGroupChat{
			{ChatID: -100, Name: "Group", Mode: "active_post"},
		},
		Users: []User{
			{TelegramID: 1, DisplayName: "Admin", Tier: TierPilotAdmin, Timezone: "UTC"},
		},
	}
	if err := w.Validate(); err == nil {
		t.Fatal("expected error for non-silent group chat mode")
	}
}

func TestValidateRequiresAdmin(t *testing.T) {
	w := Whitelist{
		TeamID:              "t1",
		BotHandle:           "@bot",
		EmailAddress:        "desk@example.com",
		GhostbookURL:        "https://book.example.com",
		AllowedEmailDomains: []string{"example.com"},
		Users: []User{
			{TelegramID: 2, DisplayName: "Member", Tier: TierProactivePilot, Timezone: "UTC"},
		},
	}
	if err := w.Validate(); err == nil {
		t.Fatal("expected error when no pilot_admin is present")
	}
}
