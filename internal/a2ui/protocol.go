package a2ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// Version is the A2UI protocol version emitted and accepted by GhostTeam.
	Version = "v0.9"
	// ExtensionURI is the canonical A2A extension URI for A2UI v0.9.
	ExtensionURI = "https://a2ui.org/a2a-extension/a2ui/v0.9"
	// BasicCatalogID is the canonical A2UI v0.9 Basic Catalog identifier.
	BasicCatalogID = "https://a2ui.org/specification/v0_9/catalogs/basic/catalog.json"
	// MimeType is the A2UI v0.9 JSON payload media type.
	MimeType = "application/a2ui+json"
	// MetadataClientCapabilitiesKey is the A2A metadata key advertising client A2UI support.
	MetadataClientCapabilitiesKey = "a2uiClientCapabilities"
	// MetadataClientDataModelKey is the optional A2A metadata key carrying synchronized client surface state.
	MetadataClientDataModelKey = "a2uiClientDataModel"
)

var allowedBasicComponents = map[string]struct{}{
	"Column":    {},
	"Row":       {},
	"Card":      {},
	"Text":      {},
	"TextField": {},
	"Button":    {},
	"Divider":   {},
}

// ServerMessage is a single A2UI v0.9 server-to-client control envelope.
type ServerMessage struct {
	Version          string            `json:"version"`
	CreateSurface    *CreateSurface    `json:"createSurface,omitempty"`
	UpdateComponents *UpdateComponents `json:"updateComponents,omitempty"`
	UpdateDataModel  *UpdateDataModel  `json:"updateDataModel,omitempty"`
	DeleteSurface    *DeleteSurface    `json:"deleteSurface,omitempty"`
}

// CreateSurface initializes a new client rendering surface bound to a vetted catalog.
type CreateSurface struct {
	SurfaceID     string `json:"surfaceId"`
	CatalogID     string `json:"catalogId"`
	SendDataModel bool   `json:"sendDataModel"`
}

// UpdateComponents transmits a flat component adjacency list rooted at "root".
type UpdateComponents struct {
	SurfaceID  string      `json:"surfaceId"`
	Components []Component `json:"components"`
}

// UpdateDataModel updates structured surface state at a JSON Pointer path.
type UpdateDataModel struct {
	SurfaceID string `json:"surfaceId"`
	Path      string `json:"path"`
	Value     any    `json:"value,omitempty"`
}

// DeleteSurface removes an existing surface from the client.
type DeleteSurface struct {
	SurfaceID string `json:"surfaceId"`
}

// DataBinding binds a component property to a JSON Pointer path in the surface data model.
type DataBinding struct {
	Path string `json:"path"`
}

// ComponentAction defines the client event emitted when an interactive widget is activated.
type ComponentAction struct {
	Event *ActionEvent `json:"event,omitempty"`
}

// ActionEvent specifies the server action name and bound context values for a button trigger.
type ActionEvent struct {
	Name    string         `json:"name"`
	Context map[string]any `json:"context,omitempty"`
}

// Component is a flat node in an A2UI v0.9 Basic Catalog component list.
type Component struct {
	ID        string           `json:"id"`
	Component string           `json:"component"`
	Child     string           `json:"child,omitempty"`
	Children  []string         `json:"children,omitempty"`
	Text      any              `json:"text,omitempty"`
	Label     any              `json:"label,omitempty"`
	Value     any              `json:"value,omitempty"`
	Variant   string           `json:"variant,omitempty"`
	Action    *ComponentAction `json:"action,omitempty"`
}

// ClientMessage is an A2UI v0.9 client-to-server payload delivered inside an A2A DataPart.
type ClientMessage struct {
	Version string        `json:"version"`
	Action  *ClientAction `json:"action,omitempty"`
}

// ClientAction represents a user interaction triggered from an A2UI surface.
type ClientAction struct {
	Name              string         `json:"name"`
	SurfaceID         string         `json:"surfaceId"`
	SourceComponentID string         `json:"sourceComponentId"`
	Timestamp         string         `json:"timestamp,omitempty"`
	Context           map[string]any `json:"context,omitempty"`
}

// NegotiationResult reports whether the caller negotiated A2UI v0.9 with a supported catalog.
type NegotiationResult struct {
	Active    bool
	CatalogID string
}

// Negotiate inspects A2A extension URIs and request/message metadata to determine
// whether the caller wants A2UI v0.9 output and supports GhostTeam's Basic Catalog.
func Negotiate(requestedExtensions []string, metadataMaps ...map[string]any) NegotiationResult {
	extRequested := false
	for _, raw := range requestedExtensions {
		for _, piece := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(piece), ExtensionURI) {
				extRequested = true
				break
			}
		}
		if extRequested {
			break
		}
	}

	capsFound := false
	var supportedCatalogs []string
	for _, m := range metadataMaps {
		if m == nil {
			continue
		}
		rawCaps, ok := m[MetadataClientCapabilitiesKey]
		if !ok || rawCaps == nil {
			continue
		}
		capsMap, ok := rawCaps.(map[string]any)
		if !ok {
			continue
		}
		capsFound = true
		if v09, ok := capsMap[Version].(map[string]any); ok {
			supportedCatalogs = append(supportedCatalogs, extractStringSlice(v09["supportedCatalogIds"])...)
		}
		supportedCatalogs = append(supportedCatalogs, extractStringSlice(capsMap["supportedCatalogIds"])...)
	}

	if !extRequested && !capsFound {
		return NegotiationResult{}
	}

	// When the client explicitly enumerates supportedCatalogIds, fail safe to plain text
	// if our Basic Catalog is absent.
	if len(supportedCatalogs) > 0 {
		for _, id := range supportedCatalogs {
			if strings.EqualFold(strings.TrimSpace(id), BasicCatalogID) {
				return NegotiationResult{Active: true, CatalogID: BasicCatalogID}
			}
		}
		return NegotiationResult{}
	}

	return NegotiationResult{Active: true, CatalogID: BasicCatalogID}
}

func extractStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(str); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// ParseClientAction decodes an A2UI v0.9 client action from a structured A2A DataPart value.
func ParseClientAction(data any) (*ClientAction, bool) {
	if data == nil {
		return nil, false
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, false
	}
	var msg ClientMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, false
	}
	if msg.Action == nil {
		return nil, false
	}
	if v := strings.TrimSpace(msg.Version); v != "" && v != Version {
		return nil, false
	}
	msg.Action.Name = strings.TrimSpace(msg.Action.Name)
	msg.Action.SurfaceID = strings.TrimSpace(msg.Action.SurfaceID)
	msg.Action.SourceComponentID = strings.TrimSpace(msg.Action.SourceComponentID)
	if msg.Action.Name == "" {
		return nil, false
	}
	if msg.Action.Context == nil {
		msg.Action.Context = map[string]any{}
	}
	return msg.Action, true
}

// ExtractClientDataModel returns the surface state map from a2uiClientDataModel metadata, if present.
func ExtractClientDataModel(surfaceID string, metadataMaps ...map[string]any) map[string]any {
	surfaceID = strings.TrimSpace(surfaceID)
	for _, m := range metadataMaps {
		if m == nil {
			continue
		}
		raw, ok := m[MetadataClientDataModelKey]
		if !ok || raw == nil {
			continue
		}
		dm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if surfaces, ok := dm["surfaces"].(map[string]any); ok && surfaceID != "" {
			if surf, ok := surfaces[surfaceID].(map[string]any); ok {
				return surf
			}
		}
		if surfaceID != "" {
			if surf, ok := dm[surfaceID].(map[string]any); ok {
				return surf
			}
		}
		return dm
	}
	return nil
}

// ToPlainJSON converts a ServerMessage into generic JSON maps/slices suitable for a2a.NewDataPart.
func ToPlainJSON(msg ServerMessage) (any, error) {
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateMessages verifies that a sequence of A2UI v0.9 server messages conforms to
// GhostTeam's closed Basic Catalog and adjacency invariants.
func ValidateMessages(msgs []ServerMessage) error {
	if len(msgs) == 0 {
		return errors.New("a2ui: message list is empty")
	}
	for i, m := range msgs {
		if m.Version != Version {
			return fmt.Errorf("a2ui: message[%d] version=%q, want %q", i, m.Version, Version)
		}
		ops := 0
		if m.CreateSurface != nil {
			ops++
		}
		if m.UpdateComponents != nil {
			ops++
		}
		if m.UpdateDataModel != nil {
			ops++
		}
		if m.DeleteSurface != nil {
			ops++
		}
		if ops != 1 {
			return fmt.Errorf("a2ui: message[%d] must specify exactly one operation, got %d", i, ops)
		}

		switch {
		case m.CreateSurface != nil:
			if strings.TrimSpace(m.CreateSurface.SurfaceID) == "" {
				return fmt.Errorf("a2ui: message[%d] createSurface missing surfaceId", i)
			}
			if m.CreateSurface.CatalogID != BasicCatalogID {
				return fmt.Errorf("a2ui: message[%d] unsupported catalogId %q", i, m.CreateSurface.CatalogID)
			}
		case m.UpdateDataModel != nil:
			if strings.TrimSpace(m.UpdateDataModel.SurfaceID) == "" {
				return fmt.Errorf("a2ui: message[%d] updateDataModel missing surfaceId", i)
			}
			if !strings.HasPrefix(m.UpdateDataModel.Path, "/") {
				return fmt.Errorf("a2ui: message[%d] updateDataModel path %q must start with /", i, m.UpdateDataModel.Path)
			}
		case m.DeleteSurface != nil:
			if strings.TrimSpace(m.DeleteSurface.SurfaceID) == "" {
				return fmt.Errorf("a2ui: message[%d] deleteSurface missing surfaceId", i)
			}
		case m.UpdateComponents != nil:
			if err := validateComponents(i, m.UpdateComponents); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateComponents(msgIdx int, uc *UpdateComponents) error {
	if strings.TrimSpace(uc.SurfaceID) == "" {
		return fmt.Errorf("a2ui: message[%d] updateComponents missing surfaceId", msgIdx)
	}
	if len(uc.Components) == 0 {
		return fmt.Errorf("a2ui: message[%d] updateComponents has no components", msgIdx)
	}
	seen := make(map[string]struct{}, len(uc.Components))
	for _, c := range uc.Components {
		id := strings.TrimSpace(c.ID)
		if id == "" {
			return fmt.Errorf("a2ui: message[%d] component missing id", msgIdx)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("a2ui: message[%d] duplicate component id %q", msgIdx, id)
		}
		seen[id] = struct{}{}
		if _, allowed := allowedBasicComponents[c.Component]; !allowed {
			return fmt.Errorf("a2ui: message[%d] disallowed component type %q", msgIdx, c.Component)
		}
		if c.Component == "Button" {
			if strings.TrimSpace(c.Child) == "" {
				return fmt.Errorf("a2ui: message[%d] button %q missing child label component", msgIdx, id)
			}
			if c.Action == nil || c.Action.Event == nil || strings.TrimSpace(c.Action.Event.Name) == "" {
				return fmt.Errorf("a2ui: message[%d] button %q missing action.event.name", msgIdx, id)
			}
		}
	}
	if _, hasRoot := seen["root"]; !hasRoot {
		return fmt.Errorf("a2ui: message[%d] updateComponents missing root component", msgIdx)
	}
	for _, c := range uc.Components {
		if c.Child != "" {
			if _, ok := seen[c.Child]; !ok {
				return fmt.Errorf("a2ui: message[%d] component %q references missing child %q", msgIdx, c.ID, c.Child)
			}
		}
		for _, childID := range c.Children {
			if _, ok := seen[childID]; !ok {
				return fmt.Errorf("a2ui: message[%d] component %q references missing child %q", msgIdx, c.ID, childID)
			}
		}
	}
	return nil
}
