package api

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Breaking lists what in current would break a client built against
// released. Empty means current only adds.
func Breaking(released, current *Document) []string {
	c := &comparison{old: released, new: current, seen: map[string]bool{}}
	c.methods()
	c.events()
	c.streams()
	if released.Errors.Code != current.Errors.Code {
		c.fail("errors", "code changed from %d to %d", released.Errors.Code, current.Errors.Code)
	}
	c.schema("errors.data", released.Errors.Data, current.Errors.Data, toClient)
	if released.Frames != current.Frames {
		c.fail("frames", "frame types changed")
	}
	sort.Strings(c.problems)
	return c.problems
}

// direction is who reads a value, which decides what may change about it.
type direction int

const (
	toDaemon direction = iota // parameters: an old client sends them
	toClient                  // results and events: an old client reads them
)

type comparison struct {
	old, new *Document
	seen     map[string]bool
	problems []string
}

func (c *comparison) fail(path, format string, args ...any) {
	c.problems = append(c.problems, path+": "+fmt.Sprintf(format, args...))
}

func (c *comparison) access(path string, old, current Access) {
	if old == AccessOpen && current != AccessOpen {
		c.fail(path, "was open to paired devices and is now %q", current)
	}
}

func (c *comparison) methods() {
	now := map[string]DocMethod{}
	for _, m := range c.new.Methods {
		now[m.Name] = m
	}
	for _, old := range c.old.Methods {
		m, ok := now[old.Name]
		if !ok {
			c.fail(old.Name, "method removed or renamed")
			continue
		}
		c.access(old.Name, old.Access, m.Access)
		if old.ParamStructure != m.ParamStructure {
			c.fail(old.Name, "paramStructure changed")
		}
		params := map[string]DocParam{}
		for _, p := range m.Params {
			params[p.Name] = p
		}
		had := map[string]bool{}
		for _, p := range old.Params {
			had[p.Name] = p.Required
			path := old.Name + " param " + p.Name
			q, ok := params[p.Name]
			if !ok {
				c.fail(path, "removed or renamed")
				continue
			}
			c.schema(path, p.Schema, q.Schema, toDaemon)
		}
		for _, q := range m.Params {
			if q.Required && !had[q.Name] {
				c.fail(old.Name+" param "+q.Name, "is now required")
			}
		}
		c.schema(old.Name+" result", old.Result.Schema, m.Result.Schema, toClient)
	}
}

func (c *comparison) events() {
	now := map[string]DocEvent{}
	for _, e := range c.new.Events {
		now[e.Name] = e
	}
	for _, old := range c.old.Events {
		path := "event " + old.Name
		e, ok := now[old.Name]
		if !ok {
			c.fail(path, "removed or renamed")
			continue
		}
		c.access(path, old.Access, e.Access)
		c.schema(path, old.Schema, e.Schema, toClient)
	}
}

func (c *comparison) streams() {
	now := map[string]DocStream{}
	for _, s := range c.new.Streams {
		now[s.Name] = s
	}
	for _, old := range c.old.Streams {
		path := "stream " + old.Name
		s, ok := now[old.Name]
		if !ok {
			c.fail(path, "removed or renamed")
			continue
		}
		c.access(path, old.Access, s.Access)
		if old.OpenedBy != "" && old.OpenedBy != s.OpenedBy {
			c.fail(path, "is no longer opened by %s", old.OpenedBy)
		}
		if old.Resume != s.Resume || old.SlowReader != s.SlowReader {
			c.fail(path, "resume or slow-reader behaviour changed")
		}
		if old.Item != nil {
			c.schema(path+" item", old.Item, s.Item, toClient)
		}
	}
}

// resolve follows a $ref into the document it came from.
func resolve(d *Document, s *Schema) *Schema {
	if s != nil && s.Ref != "" {
		return d.Components.Schemas[strings.TrimPrefix(s.Ref, refPrefix)]
	}
	return s
}

func (c *comparison) schema(path string, old, current *Schema, dir direction) {
	if old != nil && current != nil && old.Ref != "" && current.Ref != "" {
		// A pair of types is compared once per direction: a renamed Go type
		// is no change on the wire, and a recursive one must end.
		key := fmt.Sprint(old.Ref, " ", current.Ref, " ", dir)
		if c.seen[key] {
			return
		}
		c.seen[key] = true
		// Report a record's problems under its own name, not under whichever
		// method happened to reach it first.
		path = strings.TrimPrefix(old.Ref, refPrefix)
	}
	o, n := resolve(c.old, old), resolve(c.new, current)
	if o == nil || n == nil {
		c.fail(path, "schema missing")
		return
	}
	if o.Type != n.Type || o.Format != n.Format {
		c.fail(path, "type changed from %s to %s", typeName(o), typeName(n))
		return
	}
	for _, v := range o.Enum {
		if !slices.Contains(n.Enum, v) {
			c.fail(path, "value %q removed or renamed", v)
		}
	}
	if len(o.Enum) == 0 && len(n.Enum) > 0 && dir == toDaemon {
		c.fail(path, "now accepts only a list of values")
	}
	if o.Items != nil || n.Items != nil {
		c.schema(path+"[]", o.Items, n.Items, dir)
	}
	for name, p := range o.Properties {
		q, ok := n.Properties[name]
		if !ok {
			c.fail(path+"."+name, "field removed or renamed")
			continue
		}
		c.schema(path+"."+name, p, q, dir)
	}
	switch dir {
	case toDaemon:
		for _, name := range n.Required {
			if !slices.Contains(o.Required, name) {
				c.fail(path+"."+name, "is now required")
			}
		}
	case toClient:
		for _, name := range o.Required {
			if _, kept := n.Properties[name]; kept && !slices.Contains(n.Required, name) {
				c.fail(path+"."+name, "may now be absent")
			}
		}
	}
}

func typeName(s *Schema) string {
	switch {
	case s.Type == "":
		return "any"
	case s.Format != "":
		return s.Type + " (" + s.Format + ")"
	}
	return s.Type
}
