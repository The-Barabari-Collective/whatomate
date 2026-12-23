package handlers

import (
	"strings"

	"github.com/shridarpatil/whatomate/internal/models"
)

// Words a contact can type in the middle of a flow to move around it.
//   - "back" re-asks the previous question, so a typo can be corrected.
//   - "restart" starts the current flow again from its first question.
//
// Only typed text counts (never a button tap), and only an exact match after
// trimming case, spaces and punctuation, so ordinary answers are not caught.
var (
	flowBackWords    = map[string]bool{"back": true, "go back": true, "previous": true}
	flowRestartWords = map[string]bool{"restart": true, "start over": true, "start again": true}
)

type flowNavCommand int

const (
	flowNavNone flowNavCommand = iota
	flowNavBack
	flowNavRestart
)

func parseFlowNavCommand(text string) flowNavCommand {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.Trim(t, " .!?*_~\"'")
	t = strings.Join(strings.Fields(t), " ")
	switch {
	case flowBackWords[t]:
		return flowNavBack
	case flowRestartWords[t]:
		return flowNavRestart
	}
	return flowNavNone
}

// isQuestionNode reports whether a node waits for the contact's answer.
func isQuestionNode(t string) bool {
	switch ChatNodeType(t) {
	case ChatNodePrompt, ChatNodeButtons, ChatNodeWhatsAppFlow:
		return true
	}
	return false
}

// handleFlowNavCommand applies "back" or "restart" to a session that is in a
// flow. It returns false when the text is not a navigation word, so the
// caller runs the flow as usual.
func (a *App) handleFlowNavCommand(
	account *models.WhatsAppAccount,
	contact *models.Contact,
	session *models.ChatbotSession,
	flow *models.ChatbotFlow,
	text string,
) (bool, error) {
	cmd := parseFlowNavCommand(text)
	if cmd == flowNavNone {
		return false, nil
	}
	graph, err := parseChatGraph(flow.Graph)
	if err != nil || graph == nil {
		return false, nil
	}

	switch cmd {
	case flowNavRestart:
		session.CurrentStep = ""
		session.StepRetries = 0
		session.SessionData = models.JSONB{
			"_flow_id":   flow.ID.String(),
			"_flow_name": flow.Name,
		}
	case flowNavBack:
		path, _ := session.SessionData["__path__"].([]any)
		for i := len(path) - 1; i >= 0; i-- {
			entry, _ := path[i].(map[string]any)
			nodeID, _ := entry["node"].(string)
			nodeType, _ := entry["type"].(string)
			outcome, _ := entry["outcome"].(string)
			if outcome == "" || !isQuestionNode(nodeType) {
				continue
			}
			if graph.Node(nodeID) == nil {
				// Answered in another flow (before a goto_flow); stay here.
				break
			}
			// Drop the trail from that answer on, so a second "back" goes
			// one question further.
			session.SessionData["__path__"] = path[:i]
			session.CurrentStep = nodeID
			break
		}
		// No earlier question: re-ask the current one.
		session.StepRetries = 0
	}

	// With no input, the node at CurrentStep (or the entry node after a
	// restart) sends its question again.
	return true, a.runChatGraph(account, contact, session, flow, "", "", nil)
}
