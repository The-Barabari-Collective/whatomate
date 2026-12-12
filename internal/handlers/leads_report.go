package handlers

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
)

// LeadsManagerTag is the contact tag that lets a WhatsApp contact ask the bot
// for today's leads. Add it to the manager's contact in the Contacts page.
const LeadsManagerTag = "lead-manager"

// leadsCardsPerMessage caps how many contact cards go in one message.
const leadsCardsPerMessage = 10

// leadsMaxTextLen keeps the summary under WhatsApp's 4096-character limit.
const leadsMaxTextLen = 3900

var leadsKeywordCleaner = regexp.MustCompile(`[^a-z ]+`)

// leadsReportKeywords are the messages (after lowercasing and stripping
// punctuation) that ask for today's leads.
var leadsReportKeywords = map[string]bool{
	"leads":               true,
	"leads today":         true,
	"today leads":         true,
	"todays leads":        true,
	"new leads":           true,
	"new leads today":     true,
	"any new leads":       true,
	"any new leads today": true,
}

// isLeadsReportRequest reports whether a message asks for today's leads.
func isLeadsReportRequest(messageText string) bool {
	msg := leadsKeywordCleaner.ReplaceAllString(strings.ToLower(messageText), "")
	msg = strings.Join(strings.Fields(msg), " ")
	return leadsReportKeywords[msg]
}

// contactHasTag reports whether the contact carries the tag (case-insensitive).
func contactHasTag(contact *models.Contact, tag string) bool {
	for _, t := range contact.Tags {
		if s, ok := t.(string); ok && strings.EqualFold(strings.TrimSpace(s), tag) {
			return true
		}
	}
	return false
}

// leadEntry is one lead in the report: a contact whose chatbot flow ended in
// a handoff today, with the answers the flow collected.
type leadEntry struct {
	Contact       models.Contact
	TransferredAt time.Time
	Answers       [][2]string // label, value
}

// handleLeadsReportRequest answers a lead manager's "leads today" message
// with a summary of today's leads followed by their contact cards. Returns
// true when the message was handled, so the chatbot skips it.
func (a *App) handleLeadsReportRequest(account *models.WhatsAppAccount, contact *models.Contact, messageText, buttonID string) bool {
	if buttonID != "" || !isLeadsReportRequest(messageText) || !contactHasTag(contact, LeadsManagerTag) {
		return false
	}

	loc := a.orgLocation(account.OrganizationID)
	now := time.Now().In(loc)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	leads, err := a.collectLeadsSince(account.OrganizationID, dayStart)
	if err != nil {
		a.Log.Error("Failed to collect leads for report", "error", err, "contact_id", contact.ID)
		_ = a.sendLeadsText(account, contact, "Sorry, I couldn't load today's leads. Please try again in a minute.")
		return true
	}

	if err := a.sendLeadsText(account, contact, formatLeadsSummary(leads, now, loc)); err != nil {
		a.Log.Error("Failed to send leads summary", "error", err, "contact_id", contact.ID)
		return true
	}

	for start := 0; start < len(leads); start += leadsCardsPerMessage {
		end := min(start+leadsCardsPerMessage, len(leads))
		cards := make([]whatsapp.ContactCard, 0, end-start)
		for _, l := range leads[start:end] {
			cards = append(cards, whatsapp.ContactCard{Name: leadDisplayName(l.Contact), Phone: l.Contact.PhoneNumber})
		}
		if _, err := a.SendOutgoingMessage(context.Background(), OutgoingMessageRequest{
			Account:  account,
			Contact:  contact,
			Type:     models.MessageTypeContacts,
			Contacts: cards,
		}, leadsSendOptions()); err != nil {
			a.Log.Error("Failed to send lead contact cards", "error", err, "contact_id", contact.ID)
		}
	}

	a.Log.Info("Sent leads report", "contact_id", contact.ID, "leads", len(leads))
	return true
}

// collectLeadsSince returns one entry per contact whose chatbot flow handed
// off to a human since the given time, newest first.
func (a *App) collectLeadsSince(orgID uuid.UUID, since time.Time) ([]leadEntry, error) {
	var transfers []models.AgentTransfer
	if err := a.DB.Preload("Contact").
		Where("organization_id = ? AND source = ? AND transferred_at >= ?", orgID, models.TransferSourceFlow, since).
		Order("transferred_at DESC").
		Find(&transfers).Error; err != nil {
		return nil, err
	}

	seen := make(map[uuid.UUID]bool, len(transfers))
	leads := make([]leadEntry, 0, len(transfers))
	for _, t := range transfers {
		if t.Contact == nil || seen[t.ContactID] {
			continue
		}
		seen[t.ContactID] = true

		entry := leadEntry{Contact: *t.Contact, TransferredAt: t.TransferredAt}
		var session models.ChatbotSession
		err := a.DB.Where("organization_id = ? AND contact_id = ? AND started_at <= ?",
			orgID, t.ContactID, t.TransferredAt.Add(time.Minute)).
			Order("started_at DESC").
			First(&session).Error
		if err == nil {
			entry.Answers = leadAnswers(session.SessionData)
		}
		leads = append(leads, entry)
	}
	return leads, nil
}

// leadSkipKeys are session variables the report already shows elsewhere.
var leadSkipKeys = map[string]bool{"contact_name": true, "phone_number": true, "language": true}

// leadAnswers turns the session's stored answers into label/value pairs: the
// flow name first, then the answers sorted by key. Internal keys (starting
// with "_") and the contact's own name and number are skipped.
func leadAnswers(data models.JSONB) [][2]string {
	keys := make([]string, 0, len(data))
	for k, v := range data {
		if strings.HasPrefix(k, "_") || leadSkipKeys[k] {
			continue
		}
		if answerText(v) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([][2]string, 0, len(keys)+1)
	if flow, ok := data["_flow_name"].(string); ok && strings.TrimSpace(flow) != "" {
		out = append(out, [2]string{"Flow", strings.TrimSpace(flow)})
	}
	for _, k := range keys {
		out = append(out, [2]string{humanizeKey(k), answerText(data[k])})
	}
	return out
}

// answerText renders a stored answer: text as is, and a multi-select answer
// (a list, e.g. from a WhatsApp Flow checkbox group) joined with commas.
func answerText(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.Join(parts, ", ")
	}
	return ""
}

// humanizeKey turns "project_budget" into "Project budget".
func humanizeKey(k string) string {
	k = strings.TrimSpace(strings.NewReplacer("_", " ", "-", " ").Replace(k))
	if k == "" {
		return k
	}
	return strings.ToUpper(k[:1]) + k[1:]
}

func leadDisplayName(c models.Contact) string {
	if name := strings.TrimSpace(c.ProfileName); name != "" {
		return name
	}
	return "+" + strings.TrimPrefix(c.PhoneNumber, "+")
}

// formatLeadsSummary builds the text sent before the contact cards.
func formatLeadsSummary(leads []leadEntry, now time.Time, loc *time.Location) string {
	day := now.Format("2 Jan")
	if len(leads) == 0 {
		return fmt.Sprintf("No new leads yet today (%s).", day)
	}

	var b strings.Builder
	noun := "leads"
	if len(leads) == 1 {
		noun = "lead"
	}
	fmt.Fprintf(&b, "*%d new %s today* (%s)\n", len(leads), noun, day)
	for i, l := range leads {
		var entry strings.Builder
		fmt.Fprintf(&entry, "\n*%d. %s* (+%s), %s\n", i+1, leadDisplayName(l.Contact),
			strings.TrimPrefix(l.Contact.PhoneNumber, "+"), l.TransferredAt.In(loc).Format("3:04 PM"))
		for _, ans := range l.Answers {
			fmt.Fprintf(&entry, "• %s: %s\n", ans[0], ans[1])
		}
		if b.Len()+entry.Len() > leadsMaxTextLen {
			fmt.Fprintf(&b, "\n…and %d more (see the contact cards below).\n", len(leads)-i)
			break
		}
		b.WriteString(entry.String())
	}
	b.WriteString("\nTap *Message* on a contact card below to chat with that lead.")
	return b.String()
}

func (a *App) sendLeadsText(account *models.WhatsAppAccount, contact *models.Contact, text string) error {
	_, err := a.SendOutgoingMessage(context.Background(), OutgoingMessageRequest{
		Account: account,
		Contact: contact,
		Type:    models.MessageTypeText,
		Content: text,
	}, leadsSendOptions())
	return err
}

// leadsSendOptions sends synchronously (so the summary arrives before the
// cards) without chatbot SLA tracking on the manager's chat.
func leadsSendOptions() MessageSendOptions {
	return MessageSendOptions{
		BroadcastWebSocket: true,
		DispatchWebhook:    false,
		TrackSLA:           false,
		Async:              false,
		MarkIncomingRead:   true,
	}
}

// orgLocation returns the organization's configured timezone (Settings >
// General), falling back to UTC.
func (a *App) orgLocation(orgID uuid.UUID) *time.Location {
	var org models.Organization
	if err := a.DB.Select("settings").Where("id = ?", orgID).First(&org).Error; err == nil && org.Settings != nil {
		if tz, ok := org.Settings["timezone"].(string); ok && tz != "" {
			if loc, err := time.LoadLocation(tz); err == nil {
				return loc
			}
		}
	}
	return time.UTC
}
