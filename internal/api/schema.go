package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const refPrefix = "#/components/schemas/"

// Document is openrpc.json: an OpenRPC document, plus x- members for what
// OpenRPC has no place for (access marks, events, streams, errors, frames).
type Document struct {
	OpenRPC    string      `json:"openrpc"`
	Info       DocInfo     `json:"info"`
	Methods    []DocMethod `json:"methods"`
	Events     []DocEvent  `json:"x-events"`
	Streams    []DocStream `json:"x-streams"`
	Errors     DocErrors   `json:"x-errors"`
	Frames     DocFrames   `json:"x-frames"`
	Components struct {
		Schemas map[string]*Schema `json:"schemas"`
	} `json:"components"`
}

// DocInfo is the document's info object. Version is the API version, not
// tend's: a release must not make the checked-in file out of date.
type DocInfo struct {
	Title   string `json:"title"`
	Version string `json:"version"`
}

// DocMethod is one method.
type DocMethod struct {
	Name           string     `json:"name"`
	Summary        string     `json:"summary,omitempty"`
	Access         Access     `json:"x-access"`
	ParamStructure string     `json:"paramStructure"`
	Params         []DocParam `json:"params"`
	Result         DocParam   `json:"result"`
}

// DocParam is one named parameter, or a method's result.
type DocParam struct {
	Name     string  `json:"name"`
	Required bool    `json:"required,omitempty"`
	Schema   *Schema `json:"schema"`
}

// DocEvent is one event.
type DocEvent struct {
	Name    string  `json:"name"`
	Summary string  `json:"summary,omitempty"`
	Access  Access  `json:"x-access"`
	Schema  *Schema `json:"schema"`
}

// DocStream is one kind of stream.
type DocStream struct {
	Name       string  `json:"name"`
	Access     Access  `json:"x-access"`
	OpenedBy   string  `json:"openedBy,omitempty"`
	Resume     string  `json:"resume"`
	SlowReader string  `json:"slowReader"`
	Item       *Schema `json:"item,omitempty"`
}

// DocErrors is the shape of every error that has a kind.
type DocErrors struct {
	Code int     `json:"code"`
	Data *Schema `json:"data"`
}

// DocFrames are the frame type bytes.
type DocFrames struct {
	JSON   byte `json:"json"`
	Stream byte `json:"stream"`
}

// Schema is the part of JSON Schema the generator writes. The zero value
// accepts anything.
type Schema struct {
	Ref        string             `json:"$ref,omitempty"`
	Type       string             `json:"type,omitempty"`
	Format     string             `json:"format,omitempty"`
	Enum       []string           `json:"enum,omitempty"`
	Items      *Schema            `json:"items,omitempty"`
	Properties map[string]*Schema `json:"properties,omitempty"`
	Required   []string           `json:"required,omitempty"`
}

// OpenRPC returns the contents of openrpc.json for the current types.
func OpenRPC() ([]byte, error) {
	doc, err := build(Methods(), Events(), Streams())
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encoding the schema: %w", err)
	}
	return buf.Bytes(), nil
}

func build(methods []Method, events []Event, streams []Stream) (*Document, error) {
	g := &generator{schemas: map[string]*Schema{}, types: map[string]reflect.Type{}}
	doc := &Document{
		OpenRPC: "1.3.2",
		Info:    DocInfo{Title: "tend daemon", Version: strconv.Itoa(Version)},
		Frames:  DocFrames{JSON: FrameJSON, Stream: FrameStream},
	}
	for _, m := range methods {
		if !m.Access.Valid() {
			return nil, fmt.Errorf("method %s does not say whether it is local only", m.Name)
		}
		dm := DocMethod{
			Name: m.Name, Summary: m.Summary, Access: m.Access,
			ParamStructure: "by-name", Params: []DocParam{},
		}
		fields, err := g.fields(m.Params)
		if err != nil {
			return nil, fmt.Errorf("method %s: %w", m.Name, err)
		}
		for _, f := range fields {
			dm.Params = append(dm.Params, DocParam{Name: f.name, Required: f.required, Schema: f.schema})
		}
		result, err := g.schema(m.Result)
		if err != nil {
			return nil, fmt.Errorf("method %s: %w", m.Name, err)
		}
		dm.Result = DocParam{Name: "result", Schema: result}
		doc.Methods = append(doc.Methods, dm)
	}
	for _, e := range events {
		if !e.Access.Valid() {
			return nil, fmt.Errorf("event %s does not say whether it is local only", e.Name)
		}
		s, err := g.schema(e.Payload)
		if err != nil {
			return nil, fmt.Errorf("event %s: %w", e.Name, err)
		}
		doc.Events = append(doc.Events, DocEvent{Name: e.Name, Summary: e.Summary, Access: e.Access, Schema: s})
	}
	for _, st := range streams {
		if !st.Access.Valid() {
			return nil, fmt.Errorf("stream %s does not say whether it is local only", st.Name)
		}
		ds := DocStream{
			Name: st.Name, Access: st.Access, OpenedBy: st.OpenedBy,
			Resume: st.Resume, SlowReader: st.SlowReader,
		}
		if st.Item != nil {
			s, err := g.schema(st.Item)
			if err != nil {
				return nil, fmt.Errorf("stream %s: %w", st.Name, err)
			}
			ds.Item = s
		}
		doc.Streams = append(doc.Streams, ds)
	}
	data, err := g.schema(reflect.TypeFor[ErrorData]())
	if err != nil {
		return nil, err
	}
	doc.Errors = DocErrors{Code: ErrorCode, Data: data}
	doc.Components.Schemas = g.schemas
	return doc, nil
}

// generator turns Go types into schemas, collecting each struct once under
// components.
type generator struct {
	schemas map[string]*Schema
	types   map[string]reflect.Type
}

type field struct {
	name     string
	required bool
	schema   *Schema
}

type enum interface{ Values() []string }

func (g *generator) schema(t reflect.Type) (*Schema, error) {
	switch t {
	case reflect.TypeFor[time.Time]():
		return &Schema{Type: "string", Format: "date-time"}, nil
	case reflect.TypeFor[json.RawMessage]():
		return &Schema{}, nil
	}
	if e, ok := reflect.Zero(t).Interface().(enum); ok && t.Kind() == reflect.String {
		return &Schema{Type: "string", Enum: e.Values()}, nil
	}
	switch t.Kind() {
	case reflect.String:
		return &Schema{Type: "string"}, nil
	case reflect.Bool:
		return &Schema{Type: "boolean"}, nil
	case reflect.Int, reflect.Int32, reflect.Int64, reflect.Uint8, reflect.Uint32, reflect.Uint64:
		return &Schema{Type: "integer"}, nil
	case reflect.Pointer:
		return g.schema(t.Elem())
	case reflect.Slice:
		items, err := g.schema(t.Elem())
		if err != nil {
			return nil, err
		}
		return &Schema{Type: "array", Items: items}, nil
	case reflect.Struct:
		return g.object(t)
	default:
		return nil, fmt.Errorf("type %s has no schema", t)
	}
}

func (g *generator) object(t reflect.Type) (*Schema, error) {
	name := t.Name()
	if name == "" {
		return nil, fmt.Errorf("unnamed struct %s", t)
	}
	ref := &Schema{Ref: refPrefix + name}
	if seen, ok := g.types[name]; ok {
		if seen != t {
			return nil, fmt.Errorf("two types are called %s", name)
		}
		return ref, nil
	}
	g.types[name] = t
	fields, err := g.fields(t)
	if err != nil {
		return nil, err
	}
	s := &Schema{Type: "object"}
	for _, f := range fields {
		if s.Properties == nil {
			s.Properties = map[string]*Schema{}
		}
		s.Properties[f.name] = f.schema
		if f.required {
			s.Required = append(s.Required, f.name)
		}
	}
	g.schemas[name] = s
	return ref, nil
}

func (g *generator) fields(t reflect.Type) ([]field, error) {
	var out []field
	for f := range t.Fields() {
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || f.Anonymous || name == "" || name == "-" {
			return nil, fmt.Errorf("%s.%s: every field must be exported, named by a json tag and not embedded", t.Name(), f.Name)
		}
		optional := opts == "omitempty"
		if f.Type.Kind() == reflect.Pointer && !optional {
			return nil, fmt.Errorf("%s.%s: a pointer field must say omitempty", t.Name(), f.Name)
		}
		s, err := g.schema(f.Type)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t.Name(), f.Name, err)
		}
		out = append(out, field{name: name, required: !optional, schema: s})
	}
	return out, nil
}
