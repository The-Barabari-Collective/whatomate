package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newLeadsTestApp returns an app whose WhatsApp API mock records every
// message payload it receives.
func newLeadsTestApp(t *testing.T) (*App, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var payloads []map[string]any
	waServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"messages": []map[string]string{{"id": "wamid.mock_" + uuid.New().String()[:8]}},
		})
	}))
	t.Cleanup(waServer.Close)

	log := testutil.NopLogger()
	app := &App{
		DB:         testutil.SetupTestDB(t),
		Log:        log,
		WhatsApp:   whatsapp.NewWithBaseURL(log, waServer.URL),
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	}
	if rdb := testutil.SetupTestRedis(t); rdb != nil {
		app.Redis = rdb
	}
	return app, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), payloads...)
	}
}

func createLeadsContact(t *testing.T, app *App, orgID uuid.UUID, name, phone string, tags ...string) *models.Contact {
	t.Helper()
	tagList := models.JSONBArray{}
	for _, tag := range tags {
		tagList = append(tagList, tag)
	}
	c := &models.Contact{
		BaseModel:      models.BaseModel{ID: uuid.New()},
		OrganizationID: orgID,
		PhoneNumber:    phone,
		ProfileName:    name,
		Tags:           tagList,
	}
	require.NoError(t, app.DB.Create(c).Error)
	return c
}

func createLeadTransfer(t *testing.T, app *App, orgID uuid.UUID, account string, c *models.Contact, source models.TransferSource, at time.Time) {
	t.Helper()
	tr := &models.AgentTransfer{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  orgID,
		ContactID:       c.ID,
		WhatsAppAccount: account,
		PhoneNumber:     c.PhoneNumber,
		Status:          models.TransferStatusActive,
		Source:          source,
	}
	require.NoError(t, app.DB.Create(tr).Error)
	// TransferredAt is autoCreateTime; set it explicitly afterwards.
	require.NoError(t, app.DB.Model(tr).Update("transferred_at", at).Error)
}

func TestIsLeadsReportRequest(t *testing.T) {
	for _, msg := range []string{"leads today", "Leads", "  LEADS TODAY? ", "today's leads", "Any new leads today?"} {
		assert.True(t, isLeadsReportRequest(msg), msg)
	}
	for _, msg := range []string{"", "hello", "agencydemo", "how do I get more leads for my shop"} {
		assert.False(t, isLeadsReportRequest(msg), msg)
	}
}

func TestHandleLeadsReportRequest_IgnoresUntaggedContact(t *testing.T) {
	app, sent := newLeadsTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	contact := createLeadsContact(t, app, org.ID, "Someone", "911111111111")

	assert.False(t, app.handleLeadsReportRequest(account, contact, "leads today", ""))
	assert.Empty(t, sent())
}

func TestHandleLeadsReportRequest_NoLeads(t *testing.T) {
	app, sent := newLeadsTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	manager := createLeadsContact(t, app, org.ID, "Manager", "919999999999", "Lead-Manager")

	require.True(t, app.handleLeadsReportRequest(account, manager, "leads today", ""))
	payloads := sent()
	require.Len(t, payloads, 1)
	assert.Equal(t, "text", payloads[0]["type"])
	body := payloads[0]["text"].(map[string]any)["body"].(string)
	assert.Contains(t, body, "No new leads yet today")
}

func TestHandleLeadsReportRequest_SendsSummaryAndCards(t *testing.T) {
	app, sent := newLeadsTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	manager := createLeadsContact(t, app, org.ID, "Manager", "919999999999", LeadsManagerTag)

	lead := createLeadsContact(t, app, org.ID, "Priya", "917000000001")
	other := createLeadsContact(t, app, org.ID, "Old Lead", "917000000002")
	manual := createLeadsContact(t, app, org.ID, "Manual", "917000000003")

	now := time.Now()
	createLeadTransfer(t, app, org.ID, account.Name, lead, models.TransferSourceFlow, now.Add(-2*time.Minute))
	createLeadTransfer(t, app, org.ID, account.Name, lead, models.TransferSourceFlow, now.Add(-time.Minute)) // same contact twice
	createLeadTransfer(t, app, org.ID, account.Name, other, models.TransferSourceFlow, now.Add(-48*time.Hour))
	createLeadTransfer(t, app, org.ID, account.Name, manual, models.TransferSourceManual, now.Add(-time.Minute))

	session := &models.ChatbotSession{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  org.ID,
		ContactID:       lead.ID,
		WhatsAppAccount: account.Name,
		PhoneNumber:     lead.PhoneNumber,
		Status:          models.SessionStatusCompleted,
		SessionData: models.JSONB{
			"__path__":     []any{"start"},
			"_flow_name":   "Business Website",
			"contact_name": "Priya",
			"budget":       "₹25k–₹75k",
			"timeline":     "1–3 months",
			"features":     []any{"Booking", "Payments"},
		},
		LastActivityAt: now,
	}
	require.NoError(t, app.DB.Create(session).Error)
	require.NoError(t, app.DB.Model(session).Update("started_at", now.Add(-10*time.Minute)).Error)

	require.True(t, app.handleLeadsReportRequest(account, manager, "Leads today?", ""))

	payloads := sent()
	require.Len(t, payloads, 2, "summary text, then one contact-card message")

	assert.Equal(t, "text", payloads[0]["type"])
	body := payloads[0]["text"].(map[string]any)["body"].(string)
	assert.Contains(t, body, "1 new lead today")
	assert.Contains(t, body, "Priya")
	assert.Contains(t, body, "Flow: Business Website")
	assert.Contains(t, body, "Budget: ₹25k–₹75k")
	assert.Contains(t, body, "Timeline: 1–3 months")
	assert.Contains(t, body, "Features: Booking, Payments")
	assert.NotContains(t, body, "Old Lead")
	assert.NotContains(t, body, "Manual")
	assert.NotContains(t, body, "Contact name")

	assert.Equal(t, "contacts", payloads[1]["type"])
	cards := payloads[1]["contacts"].([]any)
	require.Len(t, cards, 1)
	card := cards[0].(map[string]any)
	assert.Equal(t, "Priya", card["name"].(map[string]any)["formatted_name"])
	phone := card["phones"].([]any)[0].(map[string]any)
	assert.Equal(t, "+917000000001", phone["phone"])
	assert.Equal(t, "917000000001", phone["wa_id"])

	// The card message is saved in the same shape the chat view renders.
	var saved models.Message
	require.NoError(t, app.DB.Where("contact_id = ? AND message_type = ?", manager.ID, models.MessageTypeContacts).First(&saved).Error)
	assert.True(t, strings.Contains(saved.Content, `"name":"Priya"`), saved.Content)
	assert.True(t, strings.Contains(saved.Content, `"+917000000001"`), saved.Content)
}

func TestHandleLeadsReportRequest_IgnoresButtonTaps(t *testing.T) {
	app, sent := newLeadsTestApp(t)
	org, account := createProcessorTestOrg(t, app)
	manager := createLeadsContact(t, app, org.ID, "Manager", "919999999999", LeadsManagerTag)

	assert.False(t, app.handleLeadsReportRequest(account, manager, "Leads", "btn_1"))
	assert.Empty(t, sent())
}
