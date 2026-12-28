package api

import (
	"slices"
	"testing"
)

// Each case changes a copy of the current schema the way an edit to the Go
// types would, then compares it with the unchanged one as if released.
func TestBreaking(t *testing.T) {
	method := func(d *Document, name string) *DocMethod {
		i := slices.IndexFunc(d.Methods, func(m DocMethod) bool { return m.Name == name })
		return &d.Methods[i]
	}
	param := func(d *Document, m, name string) *DocParam {
		params := method(d, m).Params
		i := slices.IndexFunc(params, func(p DocParam) bool { return p.Name == name })
		return &params[i]
	}
	record := func(d *Document, name string) *Schema { return d.Components.Schemas[name] }
	rename := func(s *Schema, from, to string) {
		s.Properties[to] = s.Properties[from]
		delete(s.Properties, from)
		if i := slices.Index(s.Required, from); i >= 0 {
			s.Required[i] = to
		}
	}
	without := func(list []string, v string) []string {
		return slices.DeleteFunc(list, func(s string) bool { return s == v })
	}

	tests := []struct {
		name   string
		change func(d *Document)
		breaks bool
	}{
		{"nothing", func(*Document) {}, false},

		{"method removed", func(d *Document) {
			d.Methods = slices.DeleteFunc(d.Methods, func(m DocMethod) bool { return m.Name == MethodRunPause })
		}, true},
		{"method renamed", func(d *Document) { method(d, MethodRunPause).Name = "run.halt" }, true},
		{"result field removed", func(d *Document) { delete(record(d, "Run").Properties, "error") }, true},
		{"result field renamed", func(d *Document) { rename(record(d, "Run"), "cwd", "dir") }, true},
		{"field of a nested record removed", func(d *Document) { delete(record(d, "ApprovalOption").Properties, "label") }, true},
		{"param removed", func(d *Document) {
			m := method(d, MethodRunList)
			m.Params = slices.DeleteFunc(m.Params, func(p DocParam) bool { return p.Name == "live_only" })
		}, true},
		{"param renamed", func(d *Document) { param(d, MethodRunList, "task_id").Name = "task" }, true},
		{"param type changed", func(d *Document) { param(d, MethodRunLog, "offset").Schema.Type = "string" }, true},
		{"result field type changed", func(d *Document) { record(d, "Run").Properties["task_number"].Type = "string" }, true},
		{"result field format changed", func(d *Document) { record(d, "Run").Properties["started_at"].Format = "" }, true},
		{"enum field becomes a number", func(d *Document) { record(d, "HelloResult").Properties["caller"] = &Schema{Type: "integer"} }, true},
		{"list item type changed", func(d *Document) { record(d, "DaemonStatusResult").Properties["api_versions"].Items.Type = "string" }, true},
		{"required param added", func(d *Document) {
			m := method(d, MethodRunGet)
			m.Params = append(m.Params, DocParam{Name: "extra", Required: true, Schema: &Schema{Type: "string"}})
		}, true},
		{"optional param made required", func(d *Document) { param(d, MethodRunList, "task_id").Required = true }, true},
		{"result field made optional", func(d *Document) {
			r := record(d, "Run")
			r.Required = without(r.Required, "cwd")
		}, true},
		{"open method made local only", func(d *Document) { method(d, MethodRunStart).Access = AccessLocal }, true},
		{"access mark dropped", func(d *Document) { method(d, MethodRunStart).Access = "" }, true},
		{"enum value removed", func(d *Document) {
			s := record(d, "Run").Properties["state"]
			s.Enum = without(s.Enum, "paused")
		}, true},
		{"error kind renamed", func(d *Document) { record(d, "ErrorData").Properties["kind"].Enum[0] = "missing" }, true},
		{"event removed", func(d *Document) { d.Events = d.Events[1:] }, true},
		{"event field removed", func(d *Document) { delete(record(d, "HeartbeatEvent").Properties, "seq") }, true},
		{"stream removed", func(d *Document) { d.Streams = d.Streams[1:] }, true},
		{"stream item field removed", func(d *Document) { delete(record(d, "TranscriptItem").Properties, "text") }, true},
		{"frame type changed", func(d *Document) { d.Frames.Stream = 2 }, true},

		{"new method", func(d *Document) {
			d.Methods = append(d.Methods, DocMethod{Name: "session.list", Access: AccessOpen})
		}, false},
		{"new optional param", func(d *Document) {
			m := method(d, MethodRunGet)
			m.Params = append(m.Params, DocParam{Name: "extra", Schema: &Schema{Type: "string"}})
		}, false},
		{"required param made optional", func(d *Document) { param(d, MethodRunStart, "cwd").Required = false }, false},
		{"new result field", func(d *Document) {
			r := record(d, "Run")
			r.Properties["extra"] = &Schema{Type: "string"}
			r.Required = append(r.Required, "extra")
		}, false},
		{"new enum value", func(d *Document) {
			s := record(d, "Run").Properties["state"]
			s.Enum = append(s.Enum, "queued")
		}, false},
		{"new error kind", func(d *Document) {
			s := record(d, "ErrorData").Properties["kind"]
			s.Enum = append(s.Enum, "rate_limited")
		}, false},
		{"local method opened", func(d *Document) { method(d, MethodDaemonStop).Access = AccessOpen }, false},
		{"record type renamed", func(d *Document) {
			d.Components.Schemas["WorkflowRun"] = record(d, "Run")
			delete(d.Components.Schemas, "Run")
			var walk func(s *Schema)
			walk = func(s *Schema) {
				if s == nil {
					return
				}
				if s.Ref == refPrefix+"Run" {
					s.Ref = refPrefix + "WorkflowRun"
				}
				walk(s.Items)
				for _, p := range s.Properties {
					walk(p)
				}
			}
			for _, s := range d.Components.Schemas {
				walk(s)
			}
		}, false},
	}
	released := currentDocument(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := currentDocument(t)
			tt.change(current)
			got := Breaking(released, current)
			if (len(got) > 0) != tt.breaks {
				t.Errorf("Breaking = %v, want breaks = %v", got, tt.breaks)
			}
		})
	}
}
