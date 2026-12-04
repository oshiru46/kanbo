package engine

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"kanbo/internal/store"
)

//go:embed prompts/chat.md
var chatPrompt string

const chatSchema = `{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`

const (
	// How much of the conversation, of the tasks and of each text the model is shown with a new message.
	maxChatHistory = 20
	maxChatShown   = 2000
	maxChatTasks   = 10
)

type chatProject struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Repo        string `json:"repo"`
	Environment string `json:"environment"`
}

type chatTask struct {
	Title string `json:"title"`
	State string `json:"state"`
}

type chatTurn struct {
	Who  string `json:"who"`
	Text string `json:"text"`
}

type chatInput struct {
	Today      string        `json:"today"`
	Project    chatProject   `json:"project"`
	Candidates []candidateIn `json:"candidates"`
	Tasks      []chatTask    `json:"tasks"`
	History    []chatTurn    `json:"history"`
	Message    string        `json:"message"`
}

// chatInputFor builds what the model is shown for one message in a project's chat. Everything the user or
// others wrote is data inside this JSON; the instructions are only in the system prompt.
func (e *Engine) chatInputFor(ctx context.Context, p store.Project, history []store.ChatMessage, message string) (chatInput, error) {
	envs, _, err := e.Store.Routing(ctx)
	if err != nil {
		return chatInput{}, err
	}
	pin := projectsIn([]store.Project{p}, envs)[0]
	in := chatInput{
		Today:      e.today(),
		Project:    chatProject{Name: pin.Name, Description: truncate(pin.Description, maxChatShown), Repo: pin.Repo, Environment: pin.Environment},
		Candidates: pin.Candidates, Tasks: []chatTask{}, History: []chatTurn{}, Message: message,
	}
	for i := range in.Candidates {
		in.Candidates[i].Title = truncate(in.Candidates[i].Title, maxChatShown)
	}
	// The tasks that candidates were started as, the ones changed latest first.
	for _, c := range p.Candidates {
		if c.TaskID == "" || len(in.Tasks) == maxChatTasks {
			continue
		}
		t, err := e.Store.GetTask(ctx, c.TaskID)
		if err != nil {
			continue // gone or merged away: nothing to show
		}
		in.Tasks = append(in.Tasks, chatTask{Title: truncate(t.Title, maxChatShown), State: t.State})
	}
	if len(history) > maxChatHistory {
		history = history[len(history)-maxChatHistory:]
	}
	for _, m := range history {
		in.History = append(in.History, chatTurn{Who: m.Who, Text: truncate(m.Text, maxChatShown)})
	}
	return in, nil
}

// ChatProject takes the user's message in a project's chat, answers it from what the project holds, and keeps
// both in the project's conversation. It only talks: nothing it says changes a candidate or starts work.
func (e *Engine) ChatProject(ctx context.Context, projectID, text string) (reply store.ChatMessage, err error) {
	text = strings.TrimSpace(text)
	p, err := e.Store.GetProject(ctx, projectID)
	if err != nil {
		return reply, err
	}
	history, err := e.Store.ListChat(ctx, projectID, maxChatHistory)
	if err != nil {
		return reply, err
	}
	// Saved first: a message the answer to which fails stays in the conversation, and can be asked again.
	if _, err := e.Store.AddChatMessage(ctx, projectID, store.ChatHuman, text); err != nil {
		return reply, err
	}
	in, err := e.chatInputFor(ctx, p, history, text)
	if err != nil {
		return reply, err
	}
	var out struct {
		Reply string `json:"reply"`
	}
	if err := e.call(ctx, "chat", "", "", e.agent(ctx, store.SettingWorkAgent, e.WorkModel), chatPrompt, chatSchema, in, &out, false); err != nil {
		return reply, fmt.Errorf("chat: %w", err)
	}
	if strings.TrimSpace(out.Reply) == "" {
		return reply, fmt.Errorf("chat: empty answer")
	}
	return e.Store.AddChatMessage(ctx, projectID, store.ChatSecretary, truncate(out.Reply, 7900))
}
