package mcpclient

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
)

const maxItems = 100

func (p Output) validate() error {
	if (p.Mode != "object" && p.Mode != "array") || len(p.Fields) == 0 || len(p.Fields) > 16 ||
		p.ArrayKey != "" && (p.Mode != "array" || !fieldPattern.MatchString(p.ArrayKey)) {
		return errors.New("invalid MCP result projection")
	}
	for name, f := range p.Fields {
		if !fieldPattern.MatchString(name) {
			return errors.New("invalid MCP result field name")
		}
		switch f.Type {
		case "string":
			if len(f.Pattern) == 0 || len(f.Pattern) > 512 {
				return errors.New("MCP string projection requires a bounded format")
			}
			if _, err := regexp.Compile(`\A(?:` + f.Pattern + `)\z`); err != nil {
				return err
			}
		case "boolean", "integer":
			if f.Pattern != "" {
				return errors.New("MCP non-string projection cannot have a pattern")
			}
		default:
			return errors.New("invalid MCP result field type")
		}
	}
	return nil
}

func (p Output) project(data []byte) (string, error) {
	if len(data) == 0 || len(data) > maxResponse {
		return "", errors.New("invalid MCP result size")
	}
	if p.Mode == "object" {
		item, err := p.projectItem(data)
		if err != nil {
			return "", err
		}
		payload, err := json.Marshal(item)
		return string(payload), err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		var envelope map[string]json.RawMessage
		if e := json.Unmarshal(data, &envelope); e != nil {
			return "", errors.Join(err, e)
		}
		if p.ArrayKey == "" {
			return "", err
		}
		if e := json.Unmarshal(envelope[p.ArrayKey], &items); e != nil {
			return "", e
		}
	}
	if items == nil {
		return "", errors.New("MCP result array is missing")
	}
	count := len(items)
	if count > maxItems {
		items = items[:maxItems]
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		projected, err := p.projectItem(item)
		if err != nil {
			return "", err
		}
		out = append(out, projected)
	}
	payload, err := json.Marshal(struct {
		Count int              `json:"count"`
		Items []map[string]any `json:"items"`
	}{count, out})
	if len(payload) > 128<<10 {
		return "", errors.New("MCP projected result exceeds limit")
	}
	return string(payload), err
}

func (p Output) projectItem(data []byte) (map[string]any, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("MCP result object is missing")
	}
	out := make(map[string]any, len(p.Fields))
	for name, f := range p.Fields {
		raw := object[name]
		switch f.Type {
		case "string":
			var value string
			pattern, err := regexp.Compile(`\A(?:` + f.Pattern + `)\z`)
			if err != nil {
				return nil, err
			}
			if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &value) != nil || len(value) > 512 || !pattern.MatchString(value) {
				return nil, errors.New("MCP result string does not match the configured format")
			}
			out[name] = value
		case "boolean":
			// Treat an omitted boolean as false (some MCP servers omit false values).
			if len(raw) > 0 && string(raw) != "true" && string(raw) != "false" {
				return nil, errors.New("invalid MCP result boolean")
			}
			out[name] = string(raw) == "true"
		case "integer":
			value, err := strconv.ParseInt(string(raw), 10, 64)
			if err != nil {
				return nil, err
			}
			out[name] = value
		}
	}
	return out, nil
}
