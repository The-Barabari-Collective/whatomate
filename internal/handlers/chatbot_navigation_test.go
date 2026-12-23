package handlers

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// enquiryTestFlow mirrors the project enquiry flow: start → name → organisation
// → "you are a" buttons → idea.
func enquiryTestFlow(t *testing.T, app *App, org *models.Organization) *models.ChatbotFlow {
	t.Helper()
	p := func(id, body, store string) map[string]any {
		return map[string]any{"id": id, "type": "prompt", "label": id, "config": map[string]any{"body": body, "store_as": store}}
	}
	flow := &models.ChatbotFlow{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		Name: "enquiry", IsEnabled: true, TriggerKeywords: models.StringArray{"project enquiry"},
		Graph: models.JSONB{"version": 2, "entry_node": "__start__",
			"nodes": []any{
				map[string]any{"id": "__start__", "type": "start", "label": "Start", "config": map[string]any{}},
				p("name", "Your name?", "name"),
				p("org", "Organisation?", "organisation"),
				map[string]any{"id": "kind", "type": "buttons", "label": "kind", "config": map[string]any{
					"body": "You are a…", "store_as": "user_type",
					"buttons": []any{map[string]any{"id": "ngo", "title": "NGO"}, map[string]any{"id": "startup", "title": "Startup"}}}},
				p("idea", "Your idea?", "idea"),
			},
			"edges": []any{
				map[string]any{"from": "__start__", "to": "name", "condition": "default"},
				map[string]any{"from": "name", "to": "org", "condition": "default"},
				map[string]any{"from": "org", "to": "kind", "condition": "default"},
				map[string]any{"from": "kind", "to": "idea", "condition": "button:ngo"},
				map[string]any{"from": "kind", "to": "idea", "condition": "button:startup"},
			}},
	}
	require.NoError(t, app.DB.Create(flow).Error)
	return flow
}

type inboundHarness struct {
	t       *testing.T
	app     *App
	account *models.WhatsAppAccount
	from    string
	n       int
}

func newInboundHarness(t *testing.T) (*inboundHarness, *models.Organization) {
	t.Helper()
	app := newProcessorTestApp(t)
	app.Config = &config.Config{}
	org, account := createProcessorTestOrg(t, app)
	require.NoError(t, app.DB.Create(&models.ChatbotSettings{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		WhatsAppAccount: account.Name, IsEnabled: true, SessionTimeoutMins: 30,
	}).Error)
	return &inboundHarness{t: t, app: app, account: account, from: "9199990" + uuid.New().String()[:5]}, org
}

func (h *inboundHarness) text(body string) {
	h.n++
	raw := fmt.Sprintf(`{"from":%q,"id":"wamid.in%d_%s","type":"text","text":{"body":%q}}`, h.from, h.n, h.from, body)
	h.deliver(raw)
}

func (h *inboundHarness) tap(id, title string) {
	h.n++
	raw := fmt.Sprintf(`{"from":%q,"id":"wamid.in%d_%s","type":"interactive","interactive":{"type":"button_reply","button_reply":{"id":%q,"title":%q}}}`, h.from, h.n, h.from, id, title)
	h.deliver(raw)
}

func (h *inboundHarness) deliver(raw string) {
	var msg IncomingTextMessage
	require.NoError(h.t, json.Unmarshal([]byte(raw), &msg))
	h.app.processIncomingMessage(h.account.PhoneID, msg, "Tester")
}

// sent returns the bodies of messages sent to the contact, oldest first.
func (h *inboundHarness) sent() []string {
	var contact models.Contact
	require.NoError(h.t, h.app.DB.Where("phone_number = ?", h.from).First(&contact).Error)
	var msgs []models.Message
	require.NoError(h.t, h.app.DB.Where("contact_id = ? AND direction = ?", contact.ID, models.DirectionOutgoing).
		Order("created_at").Find(&msgs).Error)
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

func (h *inboundHarness) session() *models.ChatbotSession {
	var contact models.Contact
	require.NoError(h.t, h.app.DB.Where("phone_number = ?", h.from).First(&contact).Error)
	var s models.ChatbotSession
	require.NoError(h.t, h.app.DB.Where("contact_id = ?", contact.ID).Order("created_at DESC").First(&s).Error)
	return &s
}

func lastOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func TestInbound_EachTypedQuestionIsSent(t *testing.T) {
	h, org := newInboundHarness(t)
	enquiryTestFlow(t, h.app, org)

	h.text("Project enquiry")
	h.text("Omer")
	assert.Equal(t, "Organisation?", lastOf(h.sent()), "the question after a typed answer must be sent")
	h.text("Barabari")
	h.tap("startup", "Startup")
	assert.Equal(t, "Your idea?", lastOf(h.sent()), "the question after a tap must be sent")

	s := h.session()
	assert.Equal(t, "Omer", s.SessionData["name"])
	assert.Equal(t, "Barabari", s.SessionData["organisation"])
	assert.Equal(t, "Startup", s.SessionData["user_type"])
}

func TestInbound_BackReasksPreviousQuestion(t *testing.T) {
	h, org := newInboundHarness(t)
	enquiryTestFlow(t, h.app, org)

	h.text("Project enquiry")
	h.text("Omr") // typo
	h.text("Barabari")
	// Now at the buttons. "back" goes to Organisation, "back" again to Name.
	h.text("Back")
	assert.Equal(t, "Organisation?", lastOf(h.sent()))
	h.text("back")
	assert.Equal(t, "Your name?", lastOf(h.sent()))
	h.text("Omer")
	assert.Equal(t, "Organisation?", lastOf(h.sent()))
	h.text("Barabari")

	s := h.session()
	assert.Equal(t, "kind", s.CurrentStep)
	assert.Equal(t, "Omer", s.SessionData["name"], "the corrected answer replaces the typo")
}

func TestInbound_BackOnFirstQuestionReasksIt(t *testing.T) {
	h, org := newInboundHarness(t)
	enquiryTestFlow(t, h.app, org)

	h.text("Project enquiry")
	h.text("back")
	sent := h.sent()
	assert.Equal(t, []string{"Your name?", "Your name?"}, sent)
	assert.Equal(t, "name", h.session().CurrentStep)
}

func TestInbound_RestartStartsFlowAgain(t *testing.T) {
	h, org := newInboundHarness(t)
	enquiryTestFlow(t, h.app, org)

	h.text("Project enquiry")
	h.text("Omer")
	h.text("Barabari")
	h.text("Start over")
	assert.Equal(t, "Your name?", lastOf(h.sent()))
	s := h.session()
	assert.Equal(t, "name", s.CurrentStep)
	assert.Nil(t, s.SessionData["organisation"], "answers are cleared on restart")
}

func TestInbound_NavWordsOnlyMatchWholeMessage(t *testing.T) {
	assert.Equal(t, flowNavBack, parseFlowNavCommand("  BACK! "))
	assert.Equal(t, flowNavRestart, parseFlowNavCommand("start   over"))
	assert.Equal(t, flowNavNone, parseFlowNavCommand("back office software"))
	assert.Equal(t, flowNavNone, parseFlowNavCommand("we restart projects often"))
}

func TestIncomingQueue_RunsOneContactInOrder(t *testing.T) {
	q := newIncomingQueue()
	var mu sync.Mutex
	var got []int
	running := 0
	overlap := false
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		q.enqueue("contact-a", func() {
			defer wg.Done()
			mu.Lock()
			running++
			if running > 1 {
				overlap = true
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			got = append(got, i)
			running--
			mu.Unlock()
		})
	}
	wg.Wait()
	assert.False(t, overlap, "messages from one contact must not run at the same time")
	for i := range got {
		assert.Equal(t, i, got[i], "messages must run in arrival order")
	}
}

func TestIncomingQueue_ContactsRunInParallel(t *testing.T) {
	q := newIncomingQueue()
	release := make(chan struct{})
	done := make(chan struct{})
	q.enqueue("contact-a", func() { <-release })
	q.enqueue("contact-b", func() { close(done) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a slow contact must not hold up another contact")
	}
	close(release)
}

func TestInbound_QueueTransferKeepsFlowNotes(t *testing.T) {
	h, org := newInboundHarness(t)
	flow := &models.ChatbotFlow{
		BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID,
		Name: "handoff", IsEnabled: true, TriggerKeywords: models.StringArray{"handoff test"},
		Graph: models.JSONB{"version": 2, "entry_node": "name",
			"nodes": []any{
				map[string]any{"id": "name", "type": "prompt", "label": "name", "config": map[string]any{"body": "Your name?", "store_as": "name"}},
				map[string]any{"id": "done", "type": "transfer", "label": "done", "config": map[string]any{
					"body": "Thanks!", "team_id": "_general", "notes": "Lead: {{name}}"}},
			},
			"edges": []any{map[string]any{"from": "name", "to": "done", "condition": "default"}}},
	}
	require.NoError(t, h.app.DB.Create(flow).Error)

	h.text("handoff test")
	h.text("Omer")

	var transfer models.AgentTransfer
	require.NoError(t, h.app.DB.Where("contact_id = ?", h.session().ContactID).First(&transfer).Error)
	assert.Equal(t, "Lead: Omer", transfer.Notes, "the general queue keeps the flow's summary for the agent")
}
