package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/tmc/langchaingo/embeddings"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/memory"
	"github.com/tmc/langchaingo/prompts"
	"github.com/tmc/langchaingo/schema"
	"github.com/tmc/langchaingo/vectorstores/redisvector"
)

type ConflictResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

type ExplanationResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

type EventReminder struct {
	Method  string `json:"method"`
	Minutes int    `json:"minutes"`
}

type MiniEvent struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Date    string `json:"date"`
}

type NavExtraction struct {
	TargetPage int `json:"target_page"`
}

type EventExtraction struct {
	Action        string          `json:"action"`
	OriginalTitle string          `json:"original_title"`
	Title         string          `json:"title"`
	StartTime     string          `json:"start_time"`
	EndTime       string          `json:"end_time"`
	Recurrence    string          `json:"recurrence"`
	IsAllDay      bool            `json:"is_all_day"`
	Description   string          `json:"description"`
	Location      string          `json:"location"`
	Reminders     []EventReminder `json:"reminders"`
	EventID       string          `json:"event_id"`
}

type CalendarState struct {
	ID    string `bson:"_id"`
	State string `bson:"state"`
}

type IntentResponse struct {
	Intent string `json:"intent"`
}

type SearchExtraction struct {
	Query string `json:"query"`
}

func getPageFromRedis(ctx context.Context, pageNum int, pageSize int) string {
	raw, err := redisClient.Get(ctx, "all_events").Result()
	if err != nil {
		return "No calendar data available in memory."
	}

	var events []MiniEvent
	json.Unmarshal([]byte(raw), &events)

	total := len(events)
	start := (pageNum - 1) * pageSize
	if start >= total || start < 0 {
		return fmt.Sprintf("Page %d is empty. Total events: %d.", pageNum, total)
	}

	end := start + pageSize
	if end > total {
		end = total
	}

	totalPages := (total + pageSize - 1) / pageSize

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("--- PAGE %d OF %d ---\n", pageNum, totalPages))
	for _, item := range events[start:end] {
		sb.WriteString(fmt.Sprintf("- [ID: %s] %s at %s\n", item.ID, item.Summary, item.Date))
	}
	return sb.String()
}

func validateAndFormatTime(timeStr string) (string, error) {
	t, err := time.Parse(time.RFC3339, timeStr)
	if err == nil {
		return t.Format(time.RFC3339), nil
	}

	t, err = time.ParseInLocation("2006-01-02T15:04:05", timeStr, time.Local)
	if err == nil {
		return t.Format(time.RFC3339), nil
	}

	t, err = time.ParseInLocation("2006-01-02", timeStr, time.Local)
	if err == nil {
		t = t.Add(9 * time.Hour)
		return t.Format(time.RFC3339), nil
	}

	return "", fmt.Errorf("unrecognizable date format")
}

func resyncVectorStore(ctx context.Context, store *redisvector.Store, events []MiniEvent) {
	iter := redisClient.Scan(ctx, 0, "doc:calendar_events_idx:*", 0).Iterator()
	for iter.Next(ctx) {
		redisClient.Del(ctx, iter.Val())
	}

	if err := indexEventsToVectorStore(ctx, store, events); err != nil {
		log.Printf("[Error] Failed to re-sync vector store: %v", err)
	}
}

func buildMessagesWithMemory(ctx context.Context, mem *memory.ConversationWindowBuffer, systemTemplate, calendarContext, userPrompt string) ([]llms.MessageContent, error) {
	historyMsgs, err := mem.ChatHistory.Messages(ctx)
	if err != nil {
		return nil, err
	}

	promptTemplate := prompts.NewChatPromptTemplate([]prompts.MessageFormatter{
		prompts.NewSystemMessagePromptTemplate(systemTemplate, []string{"calendar_context"}),
		prompts.MessagesPlaceholder{VariableName: "history"},
		prompts.NewHumanMessagePromptTemplate("{{.input}}", []string{"input"}),
	})

	chatMsgs, err := promptTemplate.FormatMessages(map[string]any{
		"calendar_context": calendarContext,
		"history":          historyMsgs,
		"input":            userPrompt,
	})
	if err != nil {
		return nil, err
	}

	var messages []llms.MessageContent
	for _, msg := range chatMsgs {
		messages = append(messages, llms.TextParts(msg.GetType(), msg.GetContent()))
	}
	return messages, nil
}

func initVectorStore(ctx context.Context, embedder embeddings.Embedder) (*redisvector.Store, error) {
	return redisvector.New(ctx,
		redisvector.WithConnectionURL("redis://localhost:6379"),
		redisvector.WithIndexName("calendar_events_idx", true),
		redisvector.WithEmbedder(embedder),
	)
}

func indexEventsToVectorStore(ctx context.Context, store *redisvector.Store, events []MiniEvent) error {
	if len(events) == 0 {
		return nil
	}
	var docs []schema.Document
	for _, ev := range events {
		docs = append(docs, schema.Document{
			PageContent: fmt.Sprintf("Event: %s | Date: %s", ev.Summary, ev.Date),
			Metadata: map[string]any{
				"id":      ev.ID,
				"summary": ev.Summary,
				"date":    ev.Date,
			},
		})
	}
	_, err := store.AddDocuments(ctx, docs)
	return err
}

func getRelevantEvents(ctx context.Context, store *redisvector.Store, query string, topK int) (string, error) {
	docs, err := store.SimilaritySearch(ctx, query, topK)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString("--- MOST RELEVANT CALENDAR EVENTS ---\n")
	for _, doc := range docs {
		id := doc.Metadata["id"]
		summary := doc.Metadata["summary"]
		date := doc.Metadata["date"]
		sb.WriteString(fmt.Sprintf("- [ID: %s] %s at %s\n", id, summary, date))
	}
	return sb.String(), nil
}
