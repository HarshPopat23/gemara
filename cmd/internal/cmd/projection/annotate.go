// SPDX-License-Identifier: Apache-2.0

package projection

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/ast"
	"cuelang.org/go/cue/build"
	"cuelang.org/go/cue/cuecontext"
	"cuelang.org/go/cue/token"
)

type fieldPathKind uint8

const (
	pathProp fieldPathKind = iota
	pathItems
	pathAdditionalProps
)

type fieldPathStep struct {
	kind fieldPathKind
	name string
}

type fieldPath struct {
	schema string
	steps  []fieldPathStep
}

func (p fieldPath) with(step fieldPathStep) fieldPath {
	next := make([]fieldPathStep, len(p.steps)+1)
	copy(next, p.steps)
	next[len(p.steps)] = step
	return fieldPath{schema: p.schema, steps: next}
}

func (p fieldPath) isDirectField(schema, name string) bool {
	return p.schema == schema && len(p.steps) == 1 && p.steps[0].kind == pathProp && p.steps[0].name == name
}

func (p fieldPath) String() string {
	var b strings.Builder
	b.WriteByte('#')
	b.WriteString(p.schema)
	for _, s := range p.steps {
		switch s.kind {
		case pathProp:
			b.WriteByte('.')
			b.WriteString(s.name)
		case pathItems:
			b.WriteString("[]")
		case pathAdditionalProps:
			b.WriteString("[*]")
		}
	}
	return b.String()
}

type fieldDefault struct {
	path  fieldPath
	value any
}

type fieldDeprecation struct {
	path   fieldPath
	reason string
}

// fieldDocs collects the doc comment of every field of every definition,
// keyed "Schema.property". The encoder cannot attach these to a $ref, so
// restoreRefDescriptions puts them back in a form OpenAPI 3.0 permits.
// A definition whose fields cannot be enumerated is an error, not a skip: it
// contributes nothing to the map, so every description it should have carried
// is dropped from the document AND from the gate that checks descriptions
// survived — the failure hiding itself, which is what this migration exists to
// stop.
func fieldDocs(v cue.Value) (map[string]string, error) {
	out := map[string]string{}
	defs, err := v.Fields(cue.Definitions(true))
	if err != nil {
		return nil, fmt.Errorf("enumerating definitions for doc comments: %w", err)
	}
	var failed []string
	for defs.Next() {
		sel := defs.Selector()
		if !sel.IsDefinition() {
			continue
		}
		schema := strings.TrimPrefix(sel.String(), "#")
		// Only a struct has fields to document. Fields() on an enum or scalar
		// alias (#Severity, #Datetime, #Email …) errors with "cannot use value
		// … as struct"; that is not a failure to enumerate, it is a definition
		// with nothing to enumerate, so it is filtered by kind rather than by
		// swallowing the error below.
		if defs.Value().IncompleteKind() != cue.StructKind {
			continue
		}
		fields, err := defs.Value().Fields(cue.Optional(true))
		if err != nil {
			failed = append(failed, fmt.Sprintf("#%s: %v", schema, err))
			continue
		}
		for fields.Next() {
			if text := docText(fields.Value()); text != "" {
				out[schema+"."+fields.Selector().Unquoted()] = text
			}
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return nil, fmt.Errorf("cannot enumerate the fields of %d definition(s), so their doc "+
			"comments would be silently dropped: %s", len(failed), strings.Join(failed, "; "))
	}
	return out, nil
}

// fieldDeprecations collects the @deprecated attribute of fields in every
// definition, including nested inline objects, lists, and dictionaries.
// Presence of an entry means the field is deprecated; its reason is the
// attribute's optional argument (empty for a bare @deprecated()).
func fieldDeprecations(v cue.Value) ([]fieldDeprecation, error) {
	var out []fieldDeprecation
	defs, err := v.Fields(cue.Definitions(true))
	if err != nil {
		return nil, fmt.Errorf("enumerating definitions for deprecations: %w", err)
	}
	var failed []string
	for defs.Next() {
		sel := defs.Selector()
		if !sel.IsDefinition() {
			continue
		}
		schema := strings.TrimPrefix(sel.String(), "#")
		if defs.Value().IncompleteKind() != cue.StructKind {
			continue
		}
		err := walkCUEValue(v, defs.Value(), fieldPath{schema: schema}, map[token.Pos]bool{}, 0, func(fv cue.Value, p fieldPath) error {
			attr := fv.Attribute("deprecated")
			if attr.Err() != nil {
				return nil
			}
			reason := ""
			if attr.NumArgs() > 0 {
				var err error
				reason, err = attr.String(0)
				if err != nil {
					return fmt.Errorf("%s: malformed @deprecated attribute: %w", p, err)
				}
			}
			out = append(out, fieldDeprecation{path: p, reason: reason})
			return nil
		})
		if err != nil {
			failed = append(failed, err.Error())
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return nil, fmt.Errorf("cannot enumerate the fields of %d definition(s), so their "+
			"deprecations would be silently dropped: %s", len(failed), strings.Join(failed, "; "))
	}
	return out, nil
}

// docText joins a value's doc comments exactly as the upstream encoder does in
// encoding/openapi's getDoc (build.go:222-236 in v0.15.4): raw comment text
// joined with a blank line, trimmed once at the end. Matching it matters
// because a restored description sits in the same document as encoder-emitted
// ones, and the two must not render differently.
func docText(v cue.Value) string {
	var parts []string
	for _, g := range v.Doc() {
		parts = append(parts, g.Text())
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// fileStatuses reads the file-level @gemara(status="…") attribute of each CUE file,
// keyed by absolute filename. This replaces reading the first ten lines of
// each file as text.
//
// Every file must declare a status. A file without one would have its
// definitions emitted without x-status, which breaking-check reads as stable,
// so a missing or legacy @status attribute is an error rather than a skip.
func fileStatuses(inst *build.Instance) (map[string]string, error) {
	out := map[string]string{}
	for _, f := range inst.Files {
		for _, d := range f.Decls {
			a, ok := d.(*ast.Attribute)
			if !ok {
				continue
			}
			key, _ := a.Split()
			if key == "status" {
				return nil, fmt.Errorf("%s: legacy @status attribute; use @gemara(status=\"…\")", f.Filename)
			}
			if key != "gemara" {
				continue
			}
			directive, err := parseFileGemaraDirective(a)
			if err != nil {
				return nil, fmt.Errorf("%s: malformed @gemara attribute: %w", f.Filename, err)
			}
			s := directive.status
			switch s {
			case "experimental", "stable", "deprecated":
			default:
				return nil, fmt.Errorf("%s: @gemara status must be experimental, stable, or deprecated, got %q", f.Filename, s)
			}
			out[f.Filename] = s
			break
		}
		if out[f.Filename] == "" {
			return nil, fmt.Errorf("%s: no file-level @gemara(status=\"…\") attribute", f.Filename)
		}
	}
	return out, nil
}

// schemaFiles maps each definition's schema name to the base name of the file
// it was declared in.
func schemaFiles(v cue.Value) map[string]string {
	out := map[string]string{}
	it, _ := v.Fields(cue.Definitions(true))
	for it.Next() {
		sel := it.Selector()
		if !sel.IsDefinition() {
			continue
		}
		if fn := it.Value().Pos().Filename(); fn != "" {
			out[strings.TrimPrefix(sel.String(), "#")] = filepath.Base(fn)
		}
	}
	return out
}

// schemaAbsFiles is schemaFiles keyed to the absolute path, for joining
// against fileStatuses.
func schemaAbsFiles(v cue.Value) map[string]string {
	out := map[string]string{}
	it, _ := v.Fields(cue.Definitions(true))
	for it.Next() {
		sel := it.Selector()
		if !sel.IsDefinition() {
			continue
		}
		if fn := it.Value().Pos().Filename(); fn != "" {
			out[strings.TrimPrefix(sel.String(), "#")] = fn
		}
	}
	return out
}

// applyStatus stamps x-status on each schema from its declaring file's
// @gemara(status="...") attribute.
func applyStatus(doc map[string]any, absFiles, statuses map[string]string) {
	components, _ := doc["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	for name, raw := range schemas {
		s, _ := raw.(map[string]any)
		if s == nil {
			continue
		}
		if status := statuses[absFiles[name]]; status != "" {
			s["x-status"] = status
		}
	}
}

// buildManifest inverts schemaFiles into the filename → schema names map the
// website consumes, with names sorted for a stable diff.
func buildManifest(files map[string]string) map[string][]string {
	out := map[string][]string{}
	for name, file := range files {
		out[file] = append(out[file], name)
	}
	for _, names := range out {
		sort.Strings(names)
	}
	return out
}

// fieldDefaults reads explicit @gemara(default=...) directives recursively
// across definitions, inline nested objects, lists, and dictionaries. The CUE
// default remains the source of validation behavior; this directive declares
// the corresponding wire-level OpenAPI default.
func fieldDefaults(v cue.Value) ([]fieldDefault, error) {
	var out []fieldDefault
	defs, err := v.Fields(cue.Definitions(true))
	if err != nil {
		return nil, fmt.Errorf("enumerating definitions for defaults: %w", err)
	}
	for defs.Next() {
		sel := defs.Selector()
		if !sel.IsDefinition() || defs.Value().IncompleteKind() != cue.StructKind {
			continue
		}
		schema := strings.TrimPrefix(sel.String(), "#")
		err := walkCUEValue(v, defs.Value(), fieldPath{schema: schema}, map[token.Pos]bool{}, 0, func(fv cue.Value, p fieldPath) error {
			attr := fv.Attribute("gemara")
			if attr.Err() != nil {
				return nil
			}
			directive, err := parseGemaraDirective(attr)
			if err != nil {
				return fmt.Errorf("%s: malformed @gemara attribute: %w", p, err)
			}
			if directive.defaultValue == nil {
				return nil
			}
			semantic, hasDefault := fv.Default()
			if !hasDefault {
				return fmt.Errorf("%s: @gemara(default=...) requires a matching CUE default", p)
			}
			expected, scalar, err := scalarDefault(semantic)
			if err != nil || !scalar || fmt.Sprint(expected) != *directive.defaultValue {
				return fmt.Errorf("%s: @gemara(default=%s) does not match its CUE default", p, *directive.defaultValue)
			}
			out = append(out, fieldDefault{path: p, value: expected})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

const maxCUEWalkDepth = 64

// isTopLevelDefRef reports whether fv is an unrefined reference to a top-level
// definition, which is already visited at its own root.
func isTopLevelDefRef(root, fv cue.Value) bool {
	refRoot, refPath := fv.ReferencePath()
	sels := refPath.Selectors()
	return len(sels) == 1 && sels[0].IsDefinition() && refRoot.Equals(root)
}

// walkCUEValue traverses struct fields, list elements, and dictionary value
// templates under val, calling fn on each visited field/element value.
// activePos guards against cycles along the current ancestor path without
// skipping independent sibling use sites.
func walkCUEValue(root, val cue.Value, path fieldPath, activePos map[token.Pos]bool, depth int, fn func(cue.Value, fieldPath) error) error {
	if depth > maxCUEWalkDepth {
		return nil
	}
	if len(path.steps) > 0 {
		if err := fn(val, path); err != nil {
			return err
		}
		if isTopLevelDefRef(root, val) {
			return nil
		}
	}
	pos := val.Pos()
	if pos.IsValid() && len(path.steps) > 0 {
		if activePos[pos] {
			return nil
		}
		activePos[pos] = true
		defer delete(activePos, pos)
	}

	switch val.IncompleteKind() {
	case cue.StructKind:
		fields, err := val.Fields(cue.Optional(true))
		if err != nil {
			return fmt.Errorf("enumerating the fields of %s: %w", path, err)
		}
		for fields.Next() {
			childPath := path.with(fieldPathStep{kind: pathProp, name: fields.Selector().Unquoted()})
			if err := walkCUEValue(root, fields.Value(), childPath, activePos, depth+1, fn); err != nil {
				return err
			}
		}
		elem := val.LookupPath(cue.MakePath(cue.AnyString))
		if elem.Exists() && elem.Err() == nil && elem.IncompleteKind() != cue.TopKind {
			childPath := path.with(fieldPathStep{kind: pathAdditionalProps})
			if err := walkCUEValue(root, elem, childPath, activePos, depth+1, fn); err != nil {
				return err
			}
		}
	case cue.ListKind:
		elem := val.LookupPath(cue.MakePath(cue.AnyIndex))
		if elem.Exists() && elem.Err() == nil {
			childPath := path.with(fieldPathStep{kind: pathItems})
			if err := walkCUEValue(root, elem, childPath, activePos, depth+1, fn); err != nil {
				return err
			}
			return nil
		}
		it, err := val.List()
		if err == nil && it.Next() {
			first := it.Value()
			if !it.Next() {
				childPath := path.with(fieldPathStep{kind: pathItems})
				if err := walkCUEValue(root, first, childPath, activePos, depth+1, fn); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func definitionFormats(v cue.Value) (map[string]string, error) {
	out := map[string]string{}
	defs, err := v.Fields(cue.Definitions(true))
	if err != nil {
		return nil, fmt.Errorf("enumerating definitions for formats: %w", err)
	}
	for defs.Next() {
		if !defs.Selector().IsDefinition() {
			continue
		}
		attr := defs.Value().Attribute("gemara")
		if attr.Err() != nil {
			continue
		}
		directive, err := parseGemaraDirective(attr)
		if err != nil {
			return nil, fmt.Errorf("#%s: malformed @gemara attribute: %w", defs.Selector(), err)
		}
		if directive.format == nil {
			continue
		}
		out[strings.TrimPrefix(defs.Selector().String(), "#")] = *directive.format
	}
	return out, nil
}

type gemaraDirective struct {
	status       string
	format       *string
	defaultValue *string
}

// parseGemaraDirective validates the closed projection-directive contract using
// CUE's parsed attribute arguments, not source-text splitting.
func parseGemaraDirective(attr cue.Attribute) (gemaraDirective, error) {
	if err := attr.Err(); err != nil {
		return gemaraDirective{}, err
	}
	var directive gemaraDirective
	for i := range attr.NumArgs() {
		key, value := attr.Arg(i)
		if value == "" {
			return gemaraDirective{}, fmt.Errorf("%q requires a value", key)
		}
		switch key {
		case "status":
			if directive.status != "" {
				return gemaraDirective{}, fmt.Errorf("duplicate \"status\" argument")
			}
			directive.status = value
		case "format":
			if directive.format != nil {
				return gemaraDirective{}, fmt.Errorf("duplicate \"format\" argument")
			}
			directive.format = &value
		case "default":
			if directive.defaultValue != nil {
				return gemaraDirective{}, fmt.Errorf("duplicate \"default\" argument")
			}
			directive.defaultValue = &value
		default:
			return gemaraDirective{}, fmt.Errorf("unknown argument %q", key)
		}
	}
	return directive, nil
}

// parseFileGemaraDirective adapts a file attribute into a CUE value so file
// directives receive the same balanced-token parser as value directives.
func parseFileGemaraDirective(attr *ast.Attribute) (gemaraDirective, error) {
	f := &ast.File{Decls: []ast.Decl{&ast.Field{
		Label: ast.NewIdent("directive"),
		Value: ast.NewIdent("_"),
		Attrs: []*ast.Attribute{attr},
	}}}
	v := cuecontext.New().BuildFile(f)
	if err := v.Err(); err != nil {
		return gemaraDirective{}, err
	}
	return parseGemaraDirective(v.LookupPath(cue.MakePath(cue.Str("directive"))).Attribute("gemara"))
}

// scalarDefault converts a CUE default to the Go value OpenAPI should carry,
// reporting false for anything that is not a scalar.
//
// A struct or list default is CUE's own bookkeeping — the open-list artefact
// FieldFilter exists to suppress — not a value a producer could omit and have
// filled in, so it is deliberately not projected.
func scalarDefault(d cue.Value) (any, bool, error) {
	switch d.Kind() {
	case cue.BoolKind:
		b, err := d.Bool()
		return b, err == nil, err
	case cue.StringKind:
		s, err := d.String()
		return s, err == nil, err
	case cue.IntKind:
		i, err := d.Int64()
		return i, err == nil, err
	case cue.FloatKind, cue.NumberKind:
		f, err := d.Float64()
		return f, err == nil, err
	}
	return nil, false, nil
}
