// Package dev is the `dev.*` methods: sending a phone an event, an alert or an
// approval by hand, to try what a client does with it. Local only.
package dev

import (
	"context"
	"encoding/json"
	"time"

	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/push"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	Events    *emit.Emitter
	Approvals *approvals.Service
	// Alert pushes a test alert and reports how many phones could take it.
	Alert func(ctx context.Context, to device.ID, a push.TestAlert) (int, error)
}

// EmitEventParams is one event to send as is: nothing checks params fit it.
type EmitEventParams struct {
	Method string          `json:"method" doc:"The event's name, such as chats.approval"`
	Params json.RawMessage `json:"params,omitempty" doc:"The event's fields; {} when left out"`
	Device string          `json:"device,omitempty" doc:"The device to send it to; every device when left out"`
}

// SendAlertParams is one alert as the phone shows it.
type SendAlertParams struct {
	Title    string            `json:"title"`
	Subtitle string            `json:"subtitle,omitempty"`
	Body     string            `json:"body,omitempty"`
	Urgent   bool              `json:"urgent,omitempty" doc:"Break through Focus, as an approval does"`
	Fields   map[string]string `json:"fields,omitempty" doc:"What a tap reads, such as chat_id"`
	Device   string            `json:"device,omitempty" doc:"The paired phone to alert; every one when left out"`
}

// SendAlertResult is how many phones had a push token to take the alert.
type SendAlertResult struct {
	Sent int `json:"sent"`
}

// AskApprovalParams is a question to put on the phones as an outside app's
// or a plugin's is, and how long to wait for the answer.
type AskApprovalParams struct {
	Title       string             `json:"title" doc:"What will happen, as a question: Ring Ada?"`
	Asker       string             `json:"asker,omitempty" doc:"Who asks; Test when left out"`
	Method      string             `json:"method,omitempty" doc:"The call that waits, such as phone.ring"`
	Input       json.RawMessage    `json:"input,omitempty" doc:"The caller's input, drawn field by field"`
	Path        string             `json:"path,omitempty" doc:"The project the question is about"`
	Options     []approvals.Option `json:"options,omitempty" doc:"The answers; Allow and Deny when left out"`
	Card        string             `json:"card,omitempty" doc:"The sheet's body, as card markup; its state comes back with the answer"`
	WaitSeconds int                `json:"wait_seconds,omitempty" doc:"How long to wait for an answer, up to 300; 60 when left out"`
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "dev.emit_event", d.emitEvent, rpc.Local)
	rpc.Add(r, "dev.send_alert", d.sendAlert, rpc.Local)
	rpc.Add(r, "dev.ask_approval", d.askApproval, rpc.Local)
}

const (
	defaultWait = 60 * time.Second
	longestWait = 300 * time.Second
)

// askApproval opens a real approval, so the phones' sheet and its answer run
// as they do for an outside app; it answers when a phone does or the wait ends.
func (d Deps) askApproval(ctx context.Context, _ rpc.Caller, a AskApprovalParams) (approvals.Answer, error) {
	wait := min(time.Duration(a.WaitSeconds)*time.Second, longestWait)
	if wait <= 0 {
		wait = defaultWait
	}
	asker := a.Asker
	if asker == "" {
		asker = "Test"
	}
	return d.Approvals.Ask(ctx, approvals.Approval{
		Title: a.Title, Asker: asker, Method: a.Method, Input: a.Input, Path: a.Path,
		Options: a.Options, Card: a.Card, From: "dev",
	}, wait)
}

func (d Deps) emitEvent(_ context.Context, _ rpc.Caller, a EmitEventParams) (rpc.Ack, error) {
	return rpc.OK, d.Events.Raw(device.ID(a.Device), a.Method, a.Params)
}

func (d Deps) sendAlert(ctx context.Context, _ rpc.Caller, a SendAlertParams) (SendAlertResult, error) {
	sent, err := d.Alert(ctx, device.ID(a.Device), push.TestAlert{
		Title: a.Title, Subtitle: a.Subtitle, Body: a.Body, Urgent: a.Urgent, Fields: a.Fields,
	})
	return SendAlertResult{Sent: sent}, err
}
