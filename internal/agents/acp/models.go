package acp

import (
	"encoding/json"

	"github.com/repogoapp/host/internal/modelname"
)

// agentModels is the model option an agent reported for its sessions: the
// option's id, to set it, its value, and the choices.
type agentModels struct {
	ConfigID string
	Current  string
	Models   []Model
}

// modelOption finds the option that picks the model among a session's
// options: the one in the model category, else one named "model".
func modelOption(options []configOption) (agentModels, bool) {
	for _, o := range options {
		if o.Category == categoryModel {
			if m, ok := selectModels(o); ok {
				return m, true
			}
		}
	}
	for _, o := range options {
		if o.ID == categoryModel {
			if m, ok := selectModels(o); ok {
				return m, true
			}
		}
	}
	return agentModels{}, false
}

// selectModels is a select option read as models, named as a phone shows
// them so a chat's label matches the picker's row; false for any other kind.
func selectModels(o configOption) (agentModels, bool) {
	models := choices(o.Options)
	if o.Type != "select" || len(models) == 0 {
		return agentModels{}, false
	}
	named := make([]modelname.Model, len(models))
	for i, m := range models {
		named[i] = modelname.Model{ID: m.ID, Name: m.Name}
	}
	for i, name := range modelname.Unique(named) {
		models[i].Name = name
	}
	return agentModels{ConfigID: o.ID, Current: o.CurrentValue, Models: models}, true
}

// choices flattens a select's options, grouped or not, into models.
func choices(raw json.RawMessage) []Model {
	var list []configChoice
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	var out []Model
	for _, c := range list {
		if c.Value != "" {
			out = append(out, Model{ID: c.Value, Name: c.Name})
		}
		for _, inner := range c.Options {
			if inner.Value != "" {
				out = append(out, Model{ID: inner.Value, Name: inner.Name})
			}
		}
	}
	return out
}
