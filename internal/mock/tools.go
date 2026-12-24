package mock

import (
	"encoding/json"
	"strings"
)

// tool is a function the model may call.
type tool struct {
	Function struct {
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// schema is the part of JSON Schema the mock needs to make up a value.
type schema struct {
	Type       json.RawMessage   `json:"type"` // a string or a list of strings
	Enum       []json.RawMessage `json:"enum"`
	Const      json.RawMessage   `json:"const"`
	Minimum    *float64          `json:"minimum"`
	MinItems   int               `json:"minItems"`
	Items      json.RawMessage   `json:"items"`
	Properties map[string]schema `json:"properties"`
	Required   []string          `json:"required"`
}

// argumentsFor returns arguments with the required parameters only, always
// the same for the same schema.
func argumentsFor(parameters json.RawMessage) string {
	var s schema
	_ = json.Unmarshal(parameters, &s) // no usable schema: no arguments
	b, err := json.Marshal(objectFor(s))
	if err != nil {
		return "{}"
	}
	return string(b)
}

func objectFor(s schema) map[string]any {
	obj := map[string]any{}
	for _, name := range s.Required {
		obj[name] = valueFor(name, s.Properties[name])
	}
	return obj
}

func valueFor(name string, s schema) any {
	if len(s.Const) > 0 {
		return s.Const
	}
	if len(s.Enum) > 0 {
		return s.Enum[0]
	}
	switch typeOf(s) {
	case "integer", "number":
		if s.Minimum != nil {
			return *s.Minimum
		}
		return 1
	case "boolean":
		return true
	case "null":
		return nil
	case "array":
		var item schema
		_ = json.Unmarshal(s.Items, &item)
		items := make([]any, s.MinItems)
		for i := range items {
			items[i] = valueFor(name, item)
		}
		return items
	case "object":
		return objectFor(s)
	}
	return "mock " + name
}

// typeOf returns the schema's type, or the first one if it lists several.
func typeOf(s schema) string {
	var one string
	if json.Unmarshal(s.Type, &one) == nil {
		return one
	}
	var many []string
	if json.Unmarshal(s.Type, &many) == nil && len(many) > 0 {
		return many[0]
	}
	return ""
}

// wantsToolCall reports whether this turn should be a tool call: there are
// tools, the caller allows them, and the user has just spoken.
func (r chatRequest) wantsToolCall() bool {
	return len(r.Tools) > 0 && strings.Trim(string(r.ToolChoice), `"`) != "none" &&
		r.Messages[len(r.Messages)-1].Role == "user"
}
