package handlers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func threeScreenForm() []any {
	opts := func(ids ...string) []any {
		out := []any{}
		for _, id := range ids {
			out = append(out, map[string]any{"id": id, "title": "Title " + id})
		}
		return out
	}
	return []any{
		map[string]any{"id": "SCREEN_A", "title": "A", "data": map[string]any{}, "layout": map[string]any{"type": "SingleColumnLayout", "children": []any{
			map[string]any{"type": "TextInput", "name": "name", "label": "Name"},
			map[string]any{"type": "CheckboxGroup", "name": "users", "label": "Users", "data-source": opts("team", "public")},
			map[string]any{"type": "Footer", "label": "Next", "on-click-action": map[string]any{"name": "navigate", "next": map[string]any{"type": "screen", "name": "SCREEN_B"}}},
		}}},
		map[string]any{"id": "SCREEN_B", "title": "B", "data": map[string]any{}, "layout": map[string]any{"type": "SingleColumnLayout", "children": []any{
			map[string]any{"type": "TextBody", "text": "Almost done"},
			map[string]any{"type": "Footer", "label": "Next", "on-click-action": map[string]any{"name": "navigate", "next": map[string]any{"type": "screen", "name": "SCREEN_C"}}},
		}}},
		map[string]any{"id": "SCREEN_C", "title": "C", "data": map[string]any{}, "layout": map[string]any{"type": "SingleColumnLayout", "children": []any{
			map[string]any{"type": "TextArea", "name": "notes", "label": "Notes"},
			map[string]any{"type": "Footer", "label": "Send", "on-click-action": map[string]any{"name": "complete", "payload": map[string]any{}}},
		}}},
	}
}

func footerAction(screen any) map[string]any {
	children := screen.(map[string]any)["layout"].(map[string]any)["children"].([]any)
	for _, c := range children {
		if a, ok := c.(map[string]any)["on-click-action"].(map[string]any); ok {
			return a
		}
	}
	return nil
}

func TestSanitizeScreens_CheckboxCarriedAsArray(t *testing.T) {
	out := sanitizeScreensForMeta(threeScreenForm())

	dataB := out[1].(map[string]any)["data"].(map[string]any)
	assert.Equal(t, "array", dataB["users"].(map[string]any)["type"], "a checkbox answer is a list")
	assert.Equal(t, map[string]any{"type": "string"}, dataB["users"].(map[string]any)["items"])
	assert.Equal(t, "string", dataB["name"].(map[string]any)["type"])

	dataC := out[2].(map[string]any)["data"].(map[string]any)
	assert.Equal(t, "array", dataC["users"].(map[string]any)["type"])
}

func TestSanitizeScreens_ScreenWithoutInputsPassesDataOn(t *testing.T) {
	out := sanitizeScreensForMeta(threeScreenForm())

	payload, ok := footerAction(out[1])["payload"].(map[string]any)
	require.True(t, ok, "screen B has no inputs but must still pass screen A's answers on")
	assert.Equal(t, "${data.name}", payload["name"])
	assert.Equal(t, "${data.users}", payload["users"])

	complete := footerAction(out[2])["payload"].(map[string]any)
	assert.Equal(t, "${data.users}", complete["users"])
	assert.Equal(t, "${form.notes}", complete["notes"])
	assert.Equal(t, true, out[2].(map[string]any)["terminal"])
}

func TestFlowAnswersWithTitles(t *testing.T) {
	app := newProcessorTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	wf := &models.WhatsAppFlow{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, WhatsAppAccount: account.Name,
		Name: "form", MetaFlowID: "meta-123", Status: "PUBLISHED", Screens: models.JSONBArray(threeScreenForm()),
	}
	require.NoError(t, app.DB.Create(wf).Error)

	got := app.flowAnswersWithTitles("meta-123", map[string]any{
		"users":      []any{"team", "public"},
		"name":       "Omer",
		"flow_token": "x",
	})
	assert.Equal(t, []any{"Title team", "Title public"}, got["users"])
	assert.Equal(t, "Omer", got["name"])
	assert.Equal(t, "Title team, Title public", processTemplate("{{users}}", got))
}
