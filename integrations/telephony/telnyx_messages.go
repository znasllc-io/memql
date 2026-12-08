package telephony

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

type telnyxAddress struct {
	PhoneNumber string `json:"phone_number"`
	Status      string `json:"status"`
}
type telnyxMedia struct {
	URL string `json:"url"`
}
type telnyxMessage struct {
	ID           string          `json:"id"`
	Direction    string          `json:"direction"`
	Type         string          `json:"type"`
	From         telnyxAddress   `json:"from"`
	To           []telnyxAddress `json:"to"`
	Text         string          `json:"text"`
	Media        []telnyxMedia   `json:"media"`
	Parts        int             `json:"parts"`
	AutoResponse string          `json:"autoresponse_type"`
	Cost         *struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	} `json:"cost"`
	ReceivedAt  string `json:"received_at"`
	CompletedAt string `json:"completed_at"`
}

func telnyxMessageValue(raw telnyxMessage) (Message, error) {
	if len(raw.To) > 1 {
		return Message{}, errors.New("telephony: multi-recipient messages are not supported")
	}
	message := Message{ProviderID: raw.ID, Direction: raw.Direction, From: raw.From.PhoneNumber, Kind: raw.Type, Text: raw.Text, Parts: raw.Parts, AutoResponse: raw.AutoResponse}
	if len(raw.To) > 0 {
		message.To = raw.To[0].PhoneNumber
		message.Status = raw.To[0].Status
	}
	if message.Direction == "inbound" {
		if raw.From.Status != "" {
			message.Status = raw.From.Status
		}
		if message.Status == "" {
			message.Status = "received"
		}
	}
	for _, media := range raw.Media {
		if media.URL != "" {
			message.MediaURLs = append(message.MediaURLs, media.URL)
		}
	}
	if message.Parts == 0 && raw.Text != "" {
		message.Parts = max(1, EstimateMessageParts(raw.Text))
	}
	if raw.Cost != nil {
		if raw.Cost.Amount == "" || raw.Cost.Currency != "USD" {
			return Message{}, errors.New("telephony: message cost must be a USD amount")
		}
		cost, err := ParseDecimalMicros(raw.Cost.Amount)
		if err != nil {
			return Message{}, err
		}
		message.CostMicros = cost
		message.CostKnown = true
	}
	message.ReceivedAt = telnyxTime(raw.ReceivedAt)
	message.FinalizedAt = telnyxTime(raw.CompletedAt)
	return message, nil
}

func telnyxTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func (p *TelnyxProvider) SendMessage(ctx context.Context, in MessageInput) (Message, error) {
	if err := ValidateMessageInput(in); err != nil {
		return Message{}, err
	}
	kind := "SMS"
	if len(in.MediaURLs) > 0 {
		kind = "MMS"
	}
	input := map[string]any{
		"from":                 in.From,
		"to":                   in.To,
		"type":                 kind,
		"use_profile_webhooks": true,
		"encoding":             "auto",
	}
	if in.Text != "" {
		input["text"] = in.Text
	}
	if len(in.MediaURLs) > 0 {
		input["media_urls"] = in.MediaURLs
	}
	var response struct {
		Data telnyxMessage `json:"data"`
	}
	if err := p.do(ctx, "message send", http.MethodPost, "/messages/long_code", in.IdempotencyKey, input, &response, true); err != nil {
		return Message{}, err
	}
	message, err := telnyxMessageValue(response.Data)
	if err != nil {
		return Message{}, Uncertain(err)
	}
	if message.ProviderID == "" {
		return Message{}, Uncertain(errors.New("message response omitted its id"))
	}
	message.NumberID = in.NumberID
	return message, nil
}

func (p *TelnyxProvider) Message(ctx context.Context, id string) (Message, error) {
	var response struct {
		Data telnyxMessage `json:"data"`
	}
	err := p.do(ctx, "message read", http.MethodGet, "/messages/"+url.PathEscape(id), "", nil, &response, false)
	if isProviderNotFound(err) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	return telnyxMessageValue(response.Data)
}
